#!/usr/bin/env bun
import { resolve } from "node:path";
import { parseArgs } from "node:util";
import { InteractiveMode, submitInteractiveInput, VERSION } from "@oh-my-pi/pi-coding-agent";
import { setInteractiveHost } from "@oh-my-pi/pi-utils/env";
import { describeComposition } from "./composition";
import { prepareLocalSession } from "./session";

const usage = `Usage: custom-agent [--profile <file>] [--pack-root <dir>]
                     [--prompt <text> | --interactive | --resume <session.jsonl> | --inspect]
                     [--cwd <dir>] [--agent-dir <dir>] [--model <provider/model[:effort]>]
                     [--session-dir <dir>]

Defaults: interactive mode, custom-agent.json in the workspace, tools/ beside the profile.
--prompt runs once in memory. --interactive opens a persistent native OMP terminal.
--resume opens the specified transcript with fresh tool instances.
--inspect prints the interactive profile, skills, packs and active tools by source without opening the terminal UI.`;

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
    },
  });
  if (values.help) {
    console.log(usage);
    return;
  }
  const { prompt, resume, inspect } = values;
  const terminal = prompt === undefined && !inspect;
  const modes = [values.interactive, resume !== undefined, prompt !== undefined, inspect];
  if (modes.filter(Boolean).length > 1 || resume === "" ||
      (prompt !== undefined && !prompt.trim()) ||
      (values["session-dir"] && (!terminal || values.resume))) throw new Error(usage);
  if (terminal && (!process.stdin.isTTY || !process.stdout.isTTY)) {
    throw new Error("Interactive sessions require a terminal. Run this command from a TTY.");
  }
  setInteractiveHost(terminal || Boolean(inspect));
  const agentDir = values["agent-dir"] === undefined ? undefined : resolve(values["agent-dir"]);
  const { session, setToolUIContext, composition, notices, assertSession, lspServers,
    mcpManager, eventBus, subagentEventBus, startBackgroundModelDiscovery, modelFallbackMessage } = await prepareLocalSession({
    profilePath: values.profile,
    packageRoot: values["pack-root"],
    cwd: values.cwd,
    agentDir,
    modelPattern: values.model,
    terminal,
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
      const details = [describeComposition(composition, session.getEnabledToolNames())];
      if (sessionFile) details.push(`Session file: ${sessionFile}`);
      details.push(...notices);
      if (modelFallbackMessage) details.push(modelFallbackMessage);
      mode.showStatus(details.join("\n"), { toast: false });
      mode.collabController.startupComplete();
      for (;;) {
        const input = await mode.getUserInput();
        assertSession();
        await submitInteractiveInput(mode, session, input);
      }
    } finally {
      mode?.stop();
      await session.dispose();
    }
  }
  try {
    if (prompt === undefined) {
      console.log(describeComposition(composition, session.getEnabledToolNames()));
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
