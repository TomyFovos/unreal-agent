package tool

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"uuid"

	"go.yaml.in/yaml/v3"
)

const (
	BashName             = "Bash"
	ViewImageName        = "ViewImage"
	SkillUseName         = "SkillUse"
	WithdrawApprovalName = "WithdrawApproval"
	// ClaudeCodeName records a call Claude Code ran itself (U21). Unreal keeps
	// its reported result as a receipt and never executes the call.
	ClaudeCodeName = "claude_code"
	// CopilotCLIName records a call the Copilot CLI ran itself, as
	// ClaudeCodeName does for Claude Code.
	CopilotCLIName = "copilot_cli"
	// AntigravityCLIName records a call the Antigravity CLI ran itself. Like
	// ClaudeCodeName it is a record-only name: it has no tool definition, is
	// never offered to a model, and submits agy's reported result as a receipt.
	AntigravityCLIName = "antigravity_cli"
)

type registry struct {
	// The selection is copied at construction and never mutated; reads need no lock.
	enabled map[string]struct{}

	mu                sync.RWMutex
	staticTranslators map[string]Translator
	skills            map[RegistrationID]Skill
	skillIDsByPath    map[string]RegistrationID
	skillOrder        []RegistrationID
}

var _ Registry = (*registry)(nil)

type StaticTranslators struct {
	ASTGrep, ASTEdit              Translator
	Read, Write, Edit, Grep, Glob Translator
	Bash                          Translator
	ViewImage                     Translator
	ClaudeCode                    Translator
	CopilotCLI                    Translator
	AntigravityCLI                Translator
}

func NewRegistry(configured StaticTranslators, enabled ...string) Registry {
	current := &registry{
		enabled:        make(map[string]struct{}, len(enabled)),
		skills:         make(map[RegistrationID]Skill),
		skillIDsByPath: make(map[string]RegistrationID),
	}
	for _, name := range enabled {
		current.enabled[name] = struct{}{}
	}
	if configured.Bash == nil {
		configured.Bash = unavailableTranslator{name: BashName}
	}
	if configured.ViewImage == nil {
		configured.ViewImage = unavailableTranslator{name: ViewImageName}
	}
	if configured.ClaudeCode == nil {
		configured.ClaudeCode = unavailableTranslator{name: ClaudeCodeName}
	}
	if configured.CopilotCLI == nil {
		configured.CopilotCLI = unavailableTranslator{name: CopilotCLIName}
	}
	if configured.AntigravityCLI == nil {
		configured.AntigravityCLI = unavailableTranslator{name: AntigravityCLIName}
	}
	current.staticTranslators = map[string]Translator{
		BashName:             configured.Bash,
		ViewImageName:        configured.ViewImage,
		SkillUseName:         &skillUseTranslator{registry: current},
		WithdrawApprovalName: withdrawApprovalTranslator{},
		ClaudeCodeName:       configured.ClaudeCode,
		CopilotCLIName:       configured.CopilotCLI,
		AntigravityCLIName:   configured.AntigravityCLI,
	}
	for name, translator := range map[string]Translator{ASTGrepName: configured.ASTGrep, ASTEditName: configured.ASTEdit, ReadName: configured.Read, WriteName: configured.Write, EditName: configured.Edit, GrepName: configured.Grep, GlobName: configured.Glob} {
		if translator == nil {
			translator = unavailableTranslator{name: name}
		}
		current.staticTranslators[name] = translator
	}
	return current
}

func (current *registry) StaticDefinitions() []Definition {
	var definitions []Definition
	for _, definition := range staticDefinitions() {
		if _, enabled := current.enabled[definition.Tool.Name]; enabled {
			if definition.Tool.Name == BashName {
				if described, ok := current.staticTranslators[BashName].(interface{ ShellDescription() string }); ok {
					definition.Tool.Description = described.ShellDescription()
				}
			}
			definitions = append(definitions, definition)
		}
	}
	return definitions
}

func (current *registry) Resolve(name string) (Translator, bool) {
	if translator, exists := current.staticTranslators[name]; exists {
		if _, enabled := current.enabled[name]; !enabled {
			return nil, false
		}
		return translator, true
	}
	return nil, false
}

// ResolveHistory retains result codecs for hidden or currently denied tools.
func (current *registry) ResolveHistory(name string) (Translator, bool) {
	translator, exists := current.staticTranslators[name]
	if _, unavailable := translator.(unavailableTranslator); unavailable {
		return nil, false
	}
	return translator, exists
}

// ResolveHistory uses a registry's independent history catalog when available.
// The fallback keeps third-party registries source-compatible.
func ResolveHistory(registry Registry, name string) (Translator, bool) {
	if history, ok := registry.(interface {
		ResolveHistory(string) (Translator, bool)
	}); ok {
		return history.ResolveHistory(name)
	}
	return registry.Resolve(name)
}

func (current *registry) RegisterSkill(skill Skill) (RegistrationID, error) {
	if err := validateSkill(skill); err != nil {
		return uuid.Nil(), err
	}
	current.mu.Lock()
	defer current.mu.Unlock()
	if _, exists := current.skillIDsByPath[skill.Path]; exists {
		return uuid.Nil(), fmt.Errorf("skill path %q is already registered", skill.Path)
	}
	for _, registered := range current.skills {
		if registered.Name == skill.Name {
			return uuid.Nil(), fmt.Errorf("skill name %q is already registered", skill.Name)
		}
	}
	id := uuid.New()
	current.skills[id] = skill
	current.skillIDsByPath[skill.Path] = id
	current.skillOrder = append(current.skillOrder, id)
	return id, nil
}

func validateSkill(skill Skill) error {
	if strings.TrimSpace(skill.Path) == "" {
		return errors.New("skill path must be set")
	}
	if strings.TrimSpace(skill.Name) == "" {
		return errors.New("skill name must be set")
	}
	if strings.TrimSpace(skill.Description) == "" {
		return errors.New("skill description must be set")
	}
	return nil
}

func (current *registry) UnregisterSkill(id RegistrationID) {
	if id == uuid.Nil() {
		return
	}
	current.mu.Lock()
	defer current.mu.Unlock()
	skill, exists := current.skills[id]
	if !exists {
		return
	}
	delete(current.skills, id)
	delete(current.skillIDsByPath, skill.Path)
	current.skillOrder = removeRegistrationID(current.skillOrder, id)
}

func (current *registry) Skills() []Skill {
	current.mu.RLock()
	defer current.mu.RUnlock()
	result := make([]Skill, 0, len(current.skills))
	for _, id := range current.skillOrder {
		result = append(result, current.skills[id])
	}
	return result
}

func (current *registry) resolveSkill(name string) (Skill, bool) {
	current.mu.RLock()
	defer current.mu.RUnlock()
	for _, id := range current.skillOrder {
		skill := current.skills[id]
		if skill.Name == name {
			return skill, true
		}
	}
	return Skill{}, false
}

func DiscoverSkills(directory string) ([]Skill, []error) {
	paths, err := filepath.Glob(filepath.Join(directory, "*", "SKILL.md"))
	if err != nil {
		return nil, []error{fmt.Errorf("find skills: %w", err)}
	}

	var skills []Skill
	var skillErrors []error
	names := make(map[string]struct{})
	for _, path := range paths {
		contents, err := os.ReadFile(path)
		if err != nil {
			skillErrors = append(skillErrors, fmt.Errorf("read skill %q: %w", path, err))
			continue
		}
		frontmatter, err := parseSkillFrontmatter(contents)
		if err != nil {
			skillErrors = append(skillErrors, fmt.Errorf("parse skill %q: %w", path, err))
			continue
		}
		skill := Skill{
			Name:        strings.TrimSpace(frontmatter.Name),
			Description: strings.TrimSpace(frontmatter.Description),
			Path:        path,
		}
		if err := validateSkill(skill); err != nil {
			skillErrors = append(skillErrors, fmt.Errorf("validate skill %q: %w", path, err))
			continue
		}
		if _, exists := names[skill.Name]; exists {
			skillErrors = append(skillErrors, fmt.Errorf("skill %q: duplicate name %q", path, skill.Name))
			continue
		}
		names[skill.Name] = struct{}{}
		skills = append(skills, skill)
	}
	return skills, skillErrors
}

type skillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

func parseSkillFrontmatter(contents []byte) (skillFrontmatter, error) {
	scanner := bufio.NewScanner(bytes.NewReader(contents))
	if !scanner.Scan() || strings.TrimSpace(scanner.Text()) != "---" {
		return skillFrontmatter{}, errors.New("missing opening YAML frontmatter delimiter")
	}

	var frontmatter bytes.Buffer
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "---" {
			var metadata skillFrontmatter
			if err := yaml.Unmarshal(frontmatter.Bytes(), &metadata); err != nil {
				return skillFrontmatter{}, fmt.Errorf("decode YAML frontmatter: %w", err)
			}
			return metadata, nil
		}
		frontmatter.WriteString(line)
		frontmatter.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return skillFrontmatter{}, fmt.Errorf("read YAML frontmatter: %w", err)
	}
	return skillFrontmatter{}, errors.New("missing closing YAML frontmatter delimiter")
}

func removeRegistrationID(ids []RegistrationID, target RegistrationID) []RegistrationID {
	for index, id := range ids {
		if id != target {
			continue
		}
		copy(ids[index:], ids[index+1:])
		ids[len(ids)-1] = uuid.Nil()
		return ids[:len(ids)-1]
	}
	return ids
}
