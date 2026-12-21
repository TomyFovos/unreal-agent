// Package agyagent runs the official, unmodified Antigravity CLI (agy) over
// ACP on the user's own Google login as Unreal's Antigravity route. One request
// is one `agy acp` process that runs agy's own agent loop. agy's
// session/request_permission requests go to Unreal's permission mode; the tool
// calls agy ran are recorded as antigravity_cli receipts. The CLI owns the
// Google login: Unreal never reads agy's credentials or settings files, and
// there is no fallback to an API key or another provider.
package agyagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// ProviderID is the Antigravity route in /model.
const ProviderID = "antigravity"

// ExternalAuthID is the credential reference the CLI owns for this route.
const ExternalAuthID = "external-antigravity"

// Config names the CLI. The Session's runtime fills in the rest per Session.
type Config struct {
	Binary    string          // absolute path of the agy CLI
	Directory string          `json:"-"` // the workspace; agy's working directory
	Environ   func() []string `json:"-"` // nil means os.Environ
	// Subagents lets the Antigravity route drive this Host's child templates
	// through the Host's own "subagent" command (U21). Zero means the Session
	// has none.
	Subagents clihost.SubagentCLI `json:"-"`
	// Results collects the tool calls agy ran itself so the record-only
	// antigravity_cli tool can submit them as receipts (design 5.5). A route
	// without Unreal tools leaves it nil and records nothing.
	Results *observed.Results `json:"-"`
}

// Client runs one agy process per request.
type Client struct {
	config   Config
	approver approver
}

// NewClient validates the per-Session configuration.
func NewClient(config Config) (*Client, error) {
	if !filepath.IsAbs(config.Binary) {
		return nil, &Error{Code: "cli_missing", Message: "absolute agy executable path required"}
	}
	if !filepath.IsAbs(config.Directory) {
		return nil, &Error{Code: "workspace_required", Message: "absolute workspace required"}
	}
	if config.Environ == nil {
		config.Environ = os.Environ
	}
	// A relative command would never match one the model writes, and an
	// empty Socket means the Host gave this Session no commands at all.
	if !filepath.IsAbs(config.Subagents.SettingsCommand) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.SettingsCommand = ""
	}
	if !filepath.IsAbs(config.Subagents.ContextCommand) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.ContextCommand = ""
	}
	if !filepath.IsAbs(config.Subagents.ChildCommand) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.ChildCommand = ""
	}
	if !filepath.IsAbs(config.Subagents.Binary) || !filepath.IsAbs(config.Subagents.Socket) {
		config.Subagents.Binary, config.Subagents.Templates = "", nil
	}
	return &Client{
		config:   config,
		approver: approver{cli: clihost.CommandPath(config.Subagents), contextCLI: config.Subagents.ContextCommand},
	}, nil
}

// Close releases nothing: every request owns and joins its own process.
func (c *Client) Close() error { return nil }

// Error says why an Antigravity turn or catalog read did not complete. Message
// is agy's own short reason when it gave one.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "Antigravity CLI: " + e.Code
	}
	return "Antigravity CLI: " + e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error {
	if e.Code == "external_reauth_required" {
		return &credential.Error{Code: e.Code}
	}
	return nil
}

// childrenUnavailable is the system prompt append when this turn may not use
// children. agy keeps a session's earlier append across resumes, so a
// non-empty append is sent every turn to replace it (wire check 2026-12-16).
const childrenUnavailable = "Unreal Agent children are not available in this turn."

// turnSubagents returns the children configuration for one turn and the
// system prompt append to send to agy. Both are rebuilt each turn, so
// /model-sub changes and availability apply from the next turn.
func (c *Client) turnSubagents(ctx context.Context, sessionID string) (clihost.SubagentCLI, string) {
	subagents := c.config.Subagents.ForTurn(ctx, sessionID)
	if clihost.SessionCommandAvailable(subagents) {
		return subagents, clihost.Prompt(subagents, "")
	}
	return clihost.SubagentCLI{}, childrenUnavailable
}

// environment passes the Host's environment to agy, minus what would bill an
// API key instead of the Google login (design 4: no API-key fallback). The
// subagent variables are dropped here and added per turn only when guidance
// is sent. Every other variable, including the user's Google login locations,
// passes through.
func environment(env []string) []string {
	drop := map[string]bool{
		"GEMINI_API_KEY": true, "GOOGLE_API_KEY": true, "GOOGLE_GENAI_API_KEY": true,
		clihost.SocketEnv: true, clihost.SessionEnv: true,
		HookBinaryEnv: true, SteeringSocketEnv: true,
	}
	var out []string
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if drop[key] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// SignIn is the login-required error: the CLI owns the Google login.
func SignIn() error {
	return &Error{Code: "external_reauth_required", Message: "sign in to the Antigravity CLI: run agy and choose Google OAuth"}
}
