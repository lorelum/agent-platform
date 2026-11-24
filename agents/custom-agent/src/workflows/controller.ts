import type { Tool } from "@oh-my-pi/pi-coding-agent";
import { loadWorkflow, type LoaderOptions, type WorkflowEntry, type WorkflowSelection } from "./loader";
import { WorkflowRuns, type ResumeEvent, type RunSnapshot } from "./run";

export interface WorkflowController {
  start(name: string, input: unknown, requestId?: string): Promise<RunSnapshot>;
  get(runId: string): RunSnapshot;
  pending(): RunSnapshot[];
  resume(runId: string, event: ResumeEvent, revision: number): Promise<RunSnapshot>;
}

export async function bindWorkflows(options: LoaderOptions & { dbPath?: string },
  selections: WorkflowSelection[], saved?: WorkflowEntry[],
) {
  const entries: WorkflowEntry[] = [];
  const tools: Tool[] = [];
  const byName = new Map<string, WorkflowEntry>();
  let db: WorkflowRuns | undefined;

  const store = () => {
    options.assertSession();
    if (!options.dbPath) throw new Error("Workflow Runs require a persistent session");
    return db ??= new WorkflowRuns({
      dbPath: options.dbPath,
      binding: { principal: options.context.sessionId, workspace: options.context.cwd },
      async resolve(ref) {
        options.assertSession();
        const entry = entries.find(entry => entry.id === ref.id && entry.version === ref.version && entry.digest === ref.digest);
        if (!entry) throw new Error("Workflow revision not selected by this session");
        return (await loadWorkflow(options, entry, entry.digest)).bound;
      },
    });
  };

  const controller: WorkflowController = {
    async start(name, input, requestId) {
      const entry = byName.get(name);
      if (!entry) throw new Error(`Workflow entry ${name} is not selected by this session`);
      return store().start({ ref: entry, input, requestId });
    },
    get(runId) { return store().get(runId); },
    pending() { return options.dbPath ? store().pending() : []; },
    resume(runId, event, revision) { return store().resume(runId, event, revision); },
  };

  if (saved && saved.length !== selections.length) throw new Error("Saved Workflow bindings do not match the profile");
  for (const [i, selection] of selections.entries()) {
    const prior = saved?.[i];
    if (prior && (selection.id !== prior.id || selection.version !== prior.version)) {
      throw new Error("Saved Workflow bindings do not match the profile");
    }
    const { entry, manifest } = await loadWorkflow(options, selection, prior?.digest);
    if (byName.has(entry.toolName)) throw new Error(`Duplicate workflow tool name ${entry.toolName}`);
    byName.set(entry.toolName, entry);
    entries.push(entry);
    tools.push({
      name: entry.toolName,
      label: entry.toolName,
      description: `${manifest.description} Starts a durable Workflow Run; any proposed write requires separate human approval.`,
      parameters: manifest.inputSchema,
      approval: "read",
      loadMode: "essential",
      async execute(callId, input) {
        const details = await controller.start(entry.toolName, input, callId);
        return { details, content: [{ type: "text", text: JSON.stringify(details) }] };
      },
    });
  }
  return { controller, tools, entries, close: () => db?.close() };
}
