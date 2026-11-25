import assert from "node:assert/strict";
import { existsSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "bun:test";
import type { BoundWorkflow } from "../../../packages/workflow-contract";
import { WorkflowRuns } from "../src/workflows/run";

const ref = { id: "publish", version: "1.0.0", digest: "original" };
const binding = { principal: "session", workspace: "workspace" };

async function temporary(run: (root: string) => Promise<void>) {
  const root = mkdtempSync(join(tmpdir(), "workflow-run-"));
  try { await run(root); } finally { rmSync(root, { recursive: true, force: true }); }
}

test("ordinary continuation updates proposals without writes; denial or rejection writes nothing", () => temporary(async root => {
  let authorized = false;
  let writes = 0;
  const workflow: BoundWorkflow = {
    ref,
    advance(_input, checkpoint, event) {
      if (event.type === "write-completed") return { type: "succeeded", result: event.result };
      const target = checkpoint === "initial" ? "changed" : "initial";
      return { type: "write", tool: "publish", input: { target }, checkpoint: target };
    },
    tools: {
      publish: {
        approval: "write", authorize: () => authorized,
        invoke(input) { writes++; return { published: input.target }; },
        recover: () => ({ found: false }),
      },
    },
  };
  const options = { dbPath: join(root, "runs.sqlite"), resolve: async () => workflow };
  const runs = new WorkflowRuns({ ...options, binding });
  const foreign = new WorkflowRuns({ ...options, binding: { ...binding, principal: "another-session" } });
  const otherWorkspace = new WorkflowRuns({ ...options, binding: { ...binding, workspace: "another-workspace" } });
  try {
    const start = await runs.start({ ref, input: { a: 1, b: 2 }, requestId: "first-call" });
    assert.deepEqual(await runs.start({ ref, input: { b: 2, a: 1 }, requestId: "first-call" }), start);
    await assert.rejects(runs.start({ ref, input: { a: 2 }, requestId: "first-call" }), /different parameters/);
    assert.throws(() => foreign.get(start.runId), /not found/);
    await assert.rejects(otherWorkspace.resume(start.runId, { type: "continue" }, start.revision), /not found/);
    assert.deepEqual(foreign.pending(), []);
    assert.deepEqual(start.waiting?.proposal?.input, { target: "initial" });
    const original = start.waiting?.proposal?.id;
    assert(original);
    const changed = await runs.resume(start.runId, { type: "continue" }, start.revision);
    const replacement = changed.waiting?.proposal?.id;
    assert(replacement);
    assert.deepEqual(changed.waiting?.proposal?.input, { target: "changed" });
    assert.notEqual(replacement, original);
    await assert.rejects(runs.resume(changed.runId, { type: "approve", proposalId: original }, changed.revision), /does not match/);
    await assert.rejects(runs.resume(changed.runId, { type: "approve", proposalId: replacement }, changed.revision), /not authorized/);
    authorized = true;
    const rejected = await runs.resume(changed.runId, { type: "reject", proposalId: replacement }, changed.revision);
    assert.equal(rejected.failure, "Write rejected");
    assert.equal(writes, 0);
    assert.deepEqual(runs.pending(), []);
    assert.deepEqual(await runs.resume(changed.runId, { type: "approve", proposalId: replacement }, changed.revision), rejected);
    const accepted = await runs.start({ ref, input: {} });
    const proposal = accepted.waiting?.proposal;
    assert(proposal);
    const result = await runs.resume(accepted.runId, { type: "approve", proposalId: proposal.id }, accepted.revision);
    assert.deepEqual(result.result, { published: "initial" });
    assert.equal(writes, 1);
  } finally {
    otherWorkspace.close();
    foreign.close();
    runs.close();
  }
}));

test("a competing process cannot advance; after process death v1 reads back the only write", () => temporary(async root => {
  const dbPath = join(root, "runs.sqlite");
  const remote = join(root, "remote.json");
  let probes = 0;
  let useWrongVersion = false;
  const resolves: string[] = [];
  const workflow: BoundWorkflow = {
    ref,
    advance(_input, _checkpoint, event) {
      if (event.type === "write-completed") return { type: "succeeded", result: event.result };
      return { type: "write", tool: "publish", input: { target: "object" }, checkpoint: null };
    },
    tools: {
      publish: {
        approval: "write", authorize: () => { throw new Error("Recovery must not authorize or replay a write"); },
        invoke: () => { throw new Error("Only the child may write"); },
        recover(input, call) {
          probes++;
          const object = JSON.parse(readFileSync(remote, "utf8"));
          return object.operation === call.id && object.target === input.target ? { found: true, result: object } : { found: false };
        },
      },
    },
  };
  const runs = new WorkflowRuns({ dbPath, binding, resolve: async requested => {
    resolves.push(requested.version);
    return useWrongVersion ? { ...workflow, ref: { ...ref, version: "2.0.0" } } : workflow;
  } });
  try {
    const pending = await runs.start({ ref, input: {} });
    const proposalId = pending.waiting?.proposal?.id;
    assert(proposalId);
    const child = Bun.spawn([process.execPath, "-e", `
      import { WorkflowRuns } from ${JSON.stringify(new URL("../src/workflows/run.ts", import.meta.url).href)};
      import { writeFileSync } from 'node:fs';
      const [dbPath, binding, pending, proposalId, remote] = ${JSON.stringify([dbPath, binding, pending, proposalId, remote])};
      const runs = new WorkflowRuns({dbPath, binding, resolve: async ref => ({
        ref, advance(){ throw new Error('write acknowledgement should be lost'); },
        tools: {publish: {
          approval:'write', authorize:()=>true, recover:()=>({found:false}),
          async invoke(input, call){
            writeFileSync(remote, JSON.stringify({operation:call.id, target:input.target, objectId:'one'}), {flag:'wx'});
            console.log('written');
            const {promise,resolve} = Promise.withResolvers();
            process.stdin.once('data', resolve);
            await promise;
            process.exit(42);
          },
        }},
      })});
      await runs.resume(pending.runId, {type:'approve',proposalId}, pending.revision);
    `], { stdin: "pipe", stdout: "pipe", stderr: "inherit" });
    try {
      const reader = child.stdout.getReader();
      const line = await reader.read();
      reader.releaseLock();
      assert.match(new TextDecoder().decode(line.value), /written/);
      const submitted = runs.get(pending.runId);
      assert.equal(submitted.waiting?.uncertain, true);
      const competing = await runs.resume(submitted.runId, { type: "continue" }, submitted.revision);
      assert.equal(competing.busy, true);
      assert.equal(probes, 0);
      child.stdin.write("crash");
      child.stdin.end();
      assert.equal(await child.exited, 42);
      useWrongVersion = true;
      await assert.rejects(runs.resume(submitted.runId, { type: "continue" }, submitted.revision), /Pinned Workflow/);
      useWrongVersion = false;
      const recovered = await runs.resume(submitted.runId, { type: "continue" }, submitted.revision);
      assert.equal(recovered.status, "succeeded");
      assert.deepEqual(recovered.result, { objectId: "one", operation: proposalId, target: "object" });
      assert.deepEqual(resolves, ["1.0.0", "1.0.0", "1.0.0"]);
      assert.equal(probes, 1);
      assert.equal(existsSync(remote), true);
    } finally {
      if (child.exitCode === null) child.kill();
      await child.exited;
    }
  } finally { runs.close(); }
}), 15_000);
