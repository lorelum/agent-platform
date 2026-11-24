import type { WorkflowController } from "./workflows/controller";
import type { RunSnapshot, WriteProposal } from "./workflows/run";

export async function workflowInput(
  controller: WorkflowController | undefined,
  text: string,
  confirm?: (run: RunSnapshot, proposal: WriteProposal) => Promise<boolean>,
): Promise<string | undefined> {
  const line = text.trim();
  if (line === "继续" || /^continue$/i.test(line)) {
    const runs = controller?.pending() ?? [];
    if (!runs.length) return;
    if (runs.length > 1) return `Choose a run with workflow continue <runId>\n${JSON.stringify(runs, null, 2)}`;
    const run = runs[0];
    if (run && controller) return JSON.stringify(await controller.resume(run.runId, { type: "continue" }, run.revision), null, 2);
    return;
  }
  if (!/^workflow(?:\s|$)/.test(line)) return;
  if (!controller) throw new Error("This session has no selected Workflow");
  const start = /^workflow start\s+(\S+)\s+([\s\S]+)$/.exec(line);
  if (start) return JSON.stringify(await controller.start(start[1], JSON.parse(start[2])), null, 2);
  if (line === "workflow list") return JSON.stringify(controller.pending(), null, 2);
  const query = /^workflow (get|continue)\s+(\S+)$/.exec(line);
  if (query) {
    const run = controller.get(query[2]);
    return JSON.stringify(query[1] === "get" ? run : await controller.resume(run.runId, { type: "continue" }, run.revision), null, 2);
  }
  const decision = /^workflow (approve|reject)\s+(\S+)\s+(\S+)$/.exec(line);
  if (decision) {
    if (!confirm) throw new Error("Workflow decisions require the interactive human confirmation dialog");
    const run = controller.get(decision[2]);
    if (run.status === "succeeded" || run.status === "failed") return JSON.stringify(run, null, 2);
    const proposal = run.waiting?.proposal;
    if (!proposal || proposal.id !== decision[3]) throw new Error("Decision does not match the current write proposal");
    if (decision[1] === "approve" && !await confirm(run, proposal)) return "Approval cancelled. No write was authorized.";
    return JSON.stringify(await controller.resume(run.runId, {
      type: decision[1] === "approve" ? "approve" : "reject", proposalId: proposal.id,
    }, run.revision), null, 2);
  }
  return "workflow start <toolName> <JSON> | list | get <runId> | continue <runId> | approve <runId> <proposalId> | reject <runId> <proposalId>";
}
