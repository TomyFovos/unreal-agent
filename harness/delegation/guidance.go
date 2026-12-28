// Package delegation holds the guidance every parent (the main Session and
// each lead) follows when it hands work to its children.
//
// The rules come from comparing the delegation records of the orchestrators
// in this project's Sessions (2026-11-30): the leads that burned quota started
// one child per read, check or wait and kept sending small follow-ups, while
// the best orchestrator gave one child a whole area with a self-contained
// brief and let it report once.
package delegation

// Guidance is appended to every parent's prompt. It does not limit how many
// children a parent may start; it describes how to size and brief them.
const Guidance = opening + `- For a Japanese task, set its title to 4–8 kanji describing the target and action (e.g. 会話履歴復元). Reuse it on retries and keep full instructions in the task.
` + closing

// GuidanceBeforeTaskTitles preserves the exact built-in delegation rules
// for leads recorded before Japanese task titles were introduced.
const GuidanceBeforeTaskTitles = opening + closing

const opening = `How to delegate:
- Assign outcomes, not steps. Give a child a whole area it can finish and verify on its own (investigation; change and its tests; preparing, running and collating a measurement), not one read, one command, one status check or one wait. Size an area so the child can finish it in one context window; give a later stage to a new child with a written handover.
- Cut the work so children do not wait on each other. Work that edits the same files, must agree on an interface, or must take turns on a shared resource goes to one child; otherwise settle the interface or the order in the briefs before starting. If you are relaying between children, the cut is wrong: move the shared part to one of them.
- Before starting a child, check whether a running child owns that area and send the work there. If that child has ended, name its brief and report (path or record locator) in the new brief and add only what changed since.
- Do a single read-only check yourself instead of starting a child for it. A check that takes more than a few reads is a task: give it to one child, together with the other read-only questions of the moment.
`

const closing = `- Write each brief so the child can work without asking: why the work matters (one or two lines); what is already known and where (results, measurements, decisions, and what must not be redone); what to read first; the concrete questions or deliverables, where to put them and the report format; what is outside the task and who works next to it; what the child may decide alone; the constraints; and when it is done. Put rules shared by many children in one file and name it instead of repeating them.
- Size the verification to the risk: name the tests and measurements that decide acceptance. Ask for repeated or long runs only when the decision needs them.
- Send a follow-up only when facts change, put everything that changed in one message, and say when no reply is needed. Children report once when done; if you need a result earlier, name it in the brief. Do not ask for progress or wait by polling.
- Keep your own context small: accept a child's work from its report and the diff it names instead of rereading whole files, and read only the parts of large documents you need.`

// Batching applies to every role: independent calls go in one response.
const Batching = `When your next tool calls do not depend on each other's results, issue them in one response: several reads or searches, a state record together with the next start or message, messages to different children. Read, search and change files in the workspace with the read, grep, glob, edit and write tools rather than Bash; use Bash for git, builds, tests and scripts. Finish still goes alone.`
