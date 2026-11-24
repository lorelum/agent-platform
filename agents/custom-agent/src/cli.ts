#!/usr/bin/env bun
import { resolve } from "node:path";
import { parseArgs } from "node:util";
import { InteractiveMode, submitInteractiveInput, VERSION } from "@oh-my-pi/pi-coding-agent";
import { setInteractiveHost } from "@oh-my-pi/pi-utils/env";
import { describeComposition } from "./composition";
import { prepareLocalSession } from "./session";
import { workflowInput } from "./workflow-input";

const usage = `Usage: custom-agent [--profile <file>] [--pack-root <dir>]
                     [--prompt <text> | --interactive | --inspect | --workflow <command>]
                     [--resume <session.jsonl>] [--cwd <dir>] [--agent-dir <dir>]
                     [--model <provider/model[:effort]>] [--session-dir <dir>]

Defaults to native OMP; --profile explicitly selects a custom definition.
--resume reopens the recorded workspace and profile revision; do not pass --profile or --pack-root.
--workflow runs a local start/list/get/continue command without dispatching a model turn.
Workflow approve/reject are interactive-only. --inspect prints the current composition.`;

async function main(): Promise<void> {
  const { values } = parseArgs({
    options: {
      help: { type: "boolean", short: "h" },
      profile: { type: "string" },
      "pack-root": { type: "string" },
      cwd: { type: "string" },
      "agent-dir": { type: "string" },
      model: { type: "string" },
      prompt: { type: "string" },
      interactive: { type: "boolean" },
      resume: { type: "string" },
      "session-dir": { type: "string" },
      inspect: { type: "boolean" },
      workflow: { type: "string" },
    },
  });
  if (values.help) {
    console.log(usage);
    return;
  }
  const { prompt, resume, inspect, workflow } = values;
  const terminal = prompt === undefined && !inspect && workflow === undefined;
  const persist = terminal || workflow !== undefined || (prompt !== undefined && values.profile !== undefined);
  if ([values.interactive, prompt !== undefined, inspect, workflow !== undefined].filter(Boolean).length > 1 ||
      resume === "" || (resume !== undefined && !terminal && workflow === undefined && !inspect) ||
      (prompt !== undefined && !prompt.trim()) || (workflow !== undefined && !workflow.trim()) ||
      (values["session-dir"] && (!persist || resume !== undefined))) throw new Error(usage);
  if (terminal && (!process.stdin.isTTY || !process.stdout.isTTY)) {
    throw new Error("Interactive sessions require a terminal. Run this command from a TTY.");
  }
  setInteractiveHost(terminal || Boolean(inspect));
  if (workflow !== undefined && /^\s*(?:approve|reject)(?:\s|$)/.test(workflow)) {
    throw new Error("Workflow decisions require the interactive terminal.");
  }
  const agentDir = values["agent-dir"] === undefined ? undefined : resolve(values["agent-dir"]);
  const { session, setToolUIContext, composition, assertSession, workflows, lspServers,
    mcpManager, eventBus, subagentEventBus, startBackgroundModelDiscovery, modelFallbackMessage } = await prepareLocalSession({
    profilePath: values.profile,
    packageRoot: values["pack-root"],
    cwd: values.cwd,
    agentDir,
    modelPattern: values.model,
    terminal,
    persist: persist || (Boolean(inspect) && resume !== undefined),
    inspect,
    sessionDir: values["session-dir"],
    resume: values.resume,
  });
  if (terminal) {
    let mode: InteractiveMode | undefined;
    try {
      mode = new InteractiveMode(session, VERSION, setToolUIContext, lspServers, mcpManager, eventBus, undefined, subagentEventBus);
      await mode.init({ suppressWelcomeIntro: Boolean(values.resume), autoStartCollab: true });
      void startBackgroundModelDiscovery?.();
      const sessionFile = session.sessionManager.getSessionFile();
      const details = [describeComposition(composition, session.getActiveToolNames())];
      if (sessionFile) details.push(`Session file: ${sessionFile}`);
      if (modelFallbackMessage) details.push(modelFallbackMessage);
      mode.showStatus(details.join("\n"), { toast: false });
      mode.collabController.startupComplete();
      for (;;) {
        const input = await mode.getUserInput();
        assertSession();
        if (!input.cancelled && !input.customType && !input.resume && !input.followUps?.length &&
            input.streamingBehavior === "steer") {
          let consumed = true;
          const ui = mode;
          try {
            const response = await workflowInput(workflows, input.text, (run, proposal) =>
              ui.showHookConfirm(`Approve Workflow write: ${proposal.tool}`, JSON.stringify({
                runId: run.runId, workflow: run.ref, proposal,
              }, null, 2)));
            consumed = response !== undefined;
            if (response !== undefined) mode.showStatus(response, { toast: false });
          } catch (error) {
            mode.showError(error instanceof Error ? error.message : String(error));
          }
          if (consumed) {
            mode.finishPendingSubmission(input);
            await mode.checkShutdownRequested();
            continue;
          }
        }
        await submitInteractiveInput(mode, session, input);
      }
    } finally {
      mode?.stop();
      await session.dispose();
    }
  }
  try {
    if (workflow !== undefined) {
      console.log(await workflowInput(workflows, `workflow ${workflow}`));
      if (!resume) console.error(`Session file: ${session.sessionManager.getSessionFile()}`);
      return;
    }
    if (prompt === undefined) {
      console.log(describeComposition(composition, session.getActiveToolNames()));
      return;
    }
    await session.prompt(prompt);
    const last = session.messages.at(-1);
    if (last?.role !== "assistant") throw new Error("OMP did not return an assistant message");
    if (last.stopReason === "error" || last.stopReason === "aborted") {
      throw new Error(last.errorMessage ?? `OMP prompt ended: ${last.stopReason}`);
    }
    console.log(last.content.flatMap(item => item.type === "text" ? [item.text] : []).join("\n"));
  } finally {
    await session.dispose();
  }
}

try {
  await main();
} catch (error) {
  for (let cause: unknown = error; cause !== undefined; cause = cause instanceof Error ? cause.cause : undefined) {
    console.error(cause instanceof Error ? cause.message : String(cause));
  }
  process.exitCode = 1;
}
