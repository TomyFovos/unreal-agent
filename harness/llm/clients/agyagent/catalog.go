package agyagent

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

// signInProblem is agy's own message when the Google login is missing.
const signInProblem = "Please sign in to view available models."

// Discover reads the models the user's Google login can select. It runs
// `agy models`, which starts no conversation and makes no model request.
func Discover(ctx context.Context, binary string, environ func() []string) (modelcatalog.Catalog, error) {
	if environ == nil {
		environ = os.Environ
	}
	// Discovery also runs on startup for unrelated models. A stalled CLI
	// must release that path even if the parent has no deadline.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "models")
	cmd.Env = environment(environ())
	isolate(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return modelcatalog.Catalog{}, &Error{Code: "cli_missing", Message: err.Error()}
	}
	waitErr := cmd.Wait()
	if strings.Contains(stdout.String(), signInProblem) || strings.Contains(stderr.String(), signInProblem) {
		return modelcatalog.Catalog{}, SignIn()
	}
	if waitErr != nil {
		return modelcatalog.Catalog{}, &Error{Code: "catalog_unavailable", Message: lastLine(stderr.String())}
	}
	models := parseModels(stdout.String())
	catalog := modelcatalog.Catalog{Source: "agy models", Available: len(models) > 0, Authoritative: true, FetchedAt: time.Now(), Models: models}
	if len(models) == 0 {
		catalog.Problem = "agy listed no models"
	}
	return catalog, nil
}

// parseModels reads `agy models`: one model per line as a slug followed by its
// display name. agy lists each effort level as its own slug and name, such as
// "gemini-4-neon-high  Gemini 4 Neon (High)". Those rows are grouped into one
// model whose ID and name drop the level suffix, whose Efforts are the listed
// levels in low, medium, high, xhigh order, and whose DefaultEffort is high
// when listed, otherwise the highest listed. Everything else, including the
// Orchestrator rows and any unrecognized shape, stays one model per slug with
// SupportsEffort false. agy prints a trailing "..." line when it truncates the
// list; that line names no model.
func parseModels(out string) []modelcatalog.Model {
	var models []modelcatalog.Model
	grouped := map[string]int{}
	levels := map[int]map[llm.ReasoningEffort]bool{}
	suffixes := []struct {
		slugSuffix, nameSuffix string
		effort                 llm.ReasoningEffort
	}{
		{"-low", " (Low)", llm.ReasoningEffortLow},
		{"-medium", " (Medium)", llm.ReasoningEffortMedium},
		{"-high", " (High)", llm.ReasoningEffortHigh},
		{"-xhigh", " (XHigh)", llm.ReasoningEffortXHigh},
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] == "..." {
			continue
		}
		slug := fields[0]
		name := strings.Join(fields[1:], " ")
		matched := false
		for _, suffix := range suffixes {
			if !strings.HasSuffix(slug, suffix.slugSuffix) || !strings.HasSuffix(name, suffix.nameSuffix) {
				continue
			}
			id := strings.TrimSuffix(slug, suffix.slugSuffix)
			baseName := strings.TrimSuffix(name, suffix.nameSuffix)
			if id == "" || baseName == "" {
				continue
			}
			index, ok := grouped[id]
			if !ok {
				yes := true
				index = len(models)
				models = append(models, modelcatalog.Model{ID: id, Name: baseName, SupportsEffort: &yes})
				grouped[id] = index
				levels[index] = map[llm.ReasoningEffort]bool{}
			}
			levels[index][suffix.effort] = true
			matched = true
			break
		}
		if matched {
			continue
		}
		no := false
		models = append(models, modelcatalog.Model{ID: slug, Name: name, SupportsEffort: &no})
	}
	for index, set := range levels {
		model := &models[index]
		for _, suffix := range suffixes {
			if set[suffix.effort] {
				model.Efforts = append(model.Efforts, suffix.effort)
			}
		}
		model.DefaultEffort = model.Efforts[len(model.Efforts)-1]
		for _, effort := range model.Efforts {
			if effort == llm.ReasoningEffortHigh {
				model.DefaultEffort = effort
				break
			}
		}
	}
	return models
}
