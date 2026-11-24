import { parseArgs } from "node:util";
import { openLocalSession } from "./session";

const usage = `Usage: bun run start --profile <file> --pack-root <dir> --prompt <text>
                     [--cwd <dir>] [--agent-dir <dir>] [--model <provider/model>]
                     [--allow-write-exec]

Run a single prompt in an in-memory OMP session. Select only trusted resources.
By default, write/exec calls that require approval are refused in this headless host.
--allow-write-exec authorizes all declared tools for this invocation.`;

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
      "allow-write-exec": { type: "boolean" },
    },
  });
  if (values.help) {
    console.log(usage);
    return;
  }
  if (!values.profile || !values["pack-root"] || !values.prompt?.trim()) throw new Error(usage);
  const session = await openLocalSession({
    profilePath: values.profile,
    packageRoot: values["pack-root"],
    cwd: values.cwd ?? process.cwd(),
    agentDir: values["agent-dir"],
    modelPattern: values.model,
    allowWriteExec: values["allow-write-exec"],
  });
  try {
    await session.prompt(values.prompt);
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
