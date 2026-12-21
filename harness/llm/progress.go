package llm

// PhaseRunningTools marks progress while the provider CLI runs its own tool
// (not an Unreal Operation). RunningTools carries the active tool names.
const PhaseRunningTools = "running_tools"

// Progress belongs to one Respond invocation. Reset starts a transport attempt;
// consumers must discard the prior attempt's partial text. Unsupported adapters
// may ignore the callback and return only their completed Response.
type Progress struct {
	Attempt uint64
	Reset   bool
	Delta   string
	Tokens  *TokenCounts
	// Phase describes provider maintenance before generation, e.g. compacting.
	Phase string `json:",omitzero"`
	// RunningTools names the CLI's running tools while Phase is PhaseRunningTools.
	RunningTools []string `json:",omitzero"`
}
