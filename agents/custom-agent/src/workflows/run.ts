import { Database } from "bun:sqlite";
import { randomUUID } from "node:crypto";
import { mkdirSync, realpathSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import type {
  BoundWorkflow, BoundWorkflowTool, JsonObject, JsonValue, WorkflowEvent, WorkflowRef,
} from "../../../../packages/workflow-contract";

export interface RunBinding {
  principal: string;
  workspace: string;
}

export type ResumeEvent =
  | { type: "continue" }
  | { type: "approve" | "reject"; proposalId: string };

export interface WriteProposal {
  id: string;
  tool: string;
  input: JsonObject;
}

export interface RunSnapshot {
  runId: string;
  ref: WorkflowRef;
  revision: number;
  status: "running" | "waiting" | "succeeded" | "failed";
  waiting?: { reason: string; proposal?: WriteProposal; uncertain?: boolean };
  result?: JsonValue;
  failure?: string;
  busy?: true;
}

type Stage =
  | { phase: "start" }
  | { phase: "waiting"; checkpoint: JsonValue; reason: string }
  | { phase: "proposal" | "submitted"; checkpoint: JsonValue; proposal: WriteProposal }
  | { phase: "received"; checkpoint: JsonValue; proposal: WriteProposal; receipt: JsonValue }
  | { phase: "succeeded"; result: JsonValue }
  | { phase: "failed"; reason: string };

interface StoredRun {
  id: string;
  ref: WorkflowRef;
  input: JsonObject;
  revision: number;
  stage: Stage;
}

interface Options {
  dbPath: string;
  binding: RunBinding;
  resolve(ref: WorkflowRef): Promise<BoundWorkflow>;
}

function json(value: unknown): JsonValue {
  if (value === null || typeof value === "boolean" || typeof value === "string") return value;
  if (typeof value === "number" && Number.isFinite(value)) return value === 0 ? 0 : value;
  if (Array.isArray(value)) return Array.from(value, element => json(element));
  if (value && typeof value === "object") {
    const prototype: unknown = Object.getPrototypeOf(value);
    if (prototype === null || prototype === Object.prototype) {
      return Object.fromEntries(Object.keys(value).sort().map(key => [key, json(Reflect.get(value, key))]));
    }
  }
  throw new Error("Workflow values must be JSON");
}

function object(value: unknown): JsonObject {
  const normalized = json(value);
  if (normalized === null || typeof normalized !== "object" || Array.isArray(normalized)) {
    throw new Error("Workflow inputs must be JSON objects");
  }
  return normalized;
}

function reason(value: string): string {
  if (typeof value !== "string" || !value.trim()) throw new Error("Workflow reason must not be empty");
  return value;
}

function sameRef(left: WorkflowRef, right: WorkflowRef): boolean {
  return left.id === right.id && left.version === right.version && left.digest === right.digest;
}

function snapshot({ id, ref, revision, stage }: StoredRun): RunSnapshot {
  const base = { runId: id, ref, revision };
  switch (stage.phase) {
    case "start":
    case "received": return { ...base, status: "running" };
    case "waiting": return { ...base, status: "waiting", waiting: { reason: stage.reason } };
    case "proposal": return { ...base, status: "waiting", waiting: { reason: "Write approval required", proposal: stage.proposal } };
    case "submitted": return { ...base, status: "waiting", waiting: { reason: "Write outcome needs read-back; the write will not be repeated", uncertain: true } };
    case "succeeded": return { ...base, status: "succeeded", result: stage.result };
    case "failed": return { ...base, status: "failed", failure: stage.reason };
  }
}

function isBusy(error: unknown): boolean {
  return !!error && typeof error === "object" && "code" in error && error.code === "SQLITE_BUSY";
}

function decode(row: { state: string }): StoredRun {
  return JSON.parse(row.state);
}

export class WorkflowRuns {
  readonly #db: Database;
  readonly #lockRoot: string;
  readonly #principal: string;
  readonly #workspace: string;
  readonly #resolve: Options["resolve"];

  constructor({ dbPath, binding, resolve: resolveWorkflow }: Options) {
    if (!binding.principal || !binding.workspace) throw new Error("Run owner and workspace are required");
    if (!dbPath || dbPath === ":memory:") throw new Error("Workflow Runs require an on-disk database");
    this.#principal = binding.principal;
    this.#workspace = binding.workspace;
    this.#resolve = resolveWorkflow;
    const path = resolve(dbPath);
    mkdirSync(dirname(path), { recursive: true });
    this.#db = new Database(path);
    try {
      this.#lockRoot = `${realpathSync(path)}.locks`;
      mkdirSync(this.#lockRoot, { recursive: true });
      this.#db.exec(`
        PRAGMA busy_timeout = 5000;
        PRAGMA journal_mode = WAL;
        PRAGMA synchronous = FULL;
        CREATE TABLE IF NOT EXISTS workflow_runs (
          id TEXT PRIMARY KEY NOT NULL,
          principal TEXT NOT NULL,
          workspace TEXT NOT NULL,
          request_id TEXT,
          terminal INTEGER NOT NULL,
          state TEXT NOT NULL,
          UNIQUE (principal, workspace, request_id)
        );
      `);
    } catch (error) {
      this.#db.close();
      throw error;
    }
  }

  close(): void {
    this.#db.close();
  }

  #load(runId: string): StoredRun {
    const row = this.#db.query<{ state: string }, [string, string, string]>(
      "SELECT state FROM workflow_runs WHERE id = ? AND principal = ? AND workspace = ?",
    ).get(runId, this.#principal, this.#workspace);
    if (!row) throw new Error("Workflow Run not found");
    return decode(row);
  }

  get(runId: string): RunSnapshot {
    return snapshot(this.#load(runId));
  }

  pending(): RunSnapshot[] {
    return this.#db.query<{ state: string }, [string, string]>(
      "SELECT state FROM workflow_runs WHERE principal = ? AND workspace = ? AND terminal = 0 ORDER BY rowid",
    ).all(this.#principal, this.#workspace).map(row => snapshot(decode(row)));
  }

  #save(run: StoredRun, stage: Stage): StoredRun {
    const next = { ...run, revision: run.revision + 1, stage };
    const terminal = stage.phase === "succeeded" || stage.phase === "failed";
    this.#db.query("UPDATE workflow_runs SET state = ?, terminal = ? WHERE id = ?")
      .run(JSON.stringify(next), Number(terminal), run.id);
    return next;
  }

  #byRequest(requestId: string, ref: WorkflowRef, input: JsonObject): StoredRun | undefined {
    const row = this.#db.query<{ state: string }, [string, string, string]>(
      "SELECT state FROM workflow_runs WHERE principal = ? AND workspace = ? AND request_id = ?",
    ).get(this.#principal, this.#workspace, requestId);
    if (!row) return undefined;
    const run = decode(row);
    if (!sameRef(run.ref, ref) || JSON.stringify(run.input) !== JSON.stringify(input)) {
      throw new Error("Workflow start request was already used with different parameters");
    }
    return run;
  }

  async #workflow(ref: WorkflowRef): Promise<BoundWorkflow> {
    const workflow = await this.#resolve({ ...ref });
    if (!sameRef(ref, workflow.ref)) throw new Error("Pinned Workflow version or digest is unavailable");
    return workflow;
  }

  async start({ ref, input: raw, requestId }: {
    ref: WorkflowRef; input: unknown; requestId?: string;
  }): Promise<RunSnapshot> {
    const pinned = { id: ref.id, version: ref.version, digest: ref.digest };
    const input = object(raw);
    if (requestId !== undefined) {
      const prior = this.#byRequest(requestId, pinned, input);
      if (prior) return snapshot(prior);
    }
    const workflow = await this.#workflow(pinned);
    workflow.validateInput?.(object(input));
    const created: StoredRun = { id: randomUUID(), ref: pinned, input, revision: 0, stage: { phase: "start" } };
    const inserted = this.#db.query(`
      INSERT INTO workflow_runs (id, principal, workspace, request_id, terminal, state)
      VALUES (?, ?, ?, ?, 0, ?) ON CONFLICT (principal, workspace, request_id) DO NOTHING
    `).run(created.id, this.#principal, this.#workspace, requestId ?? null, JSON.stringify(created));
    if (!inserted.changes && requestId !== undefined) {
      const prior = this.#byRequest(requestId, pinned, input);
      if (prior) return snapshot(prior);
    }
    return this.#exclusive(created.id, 0, run => this.#advance(run, workflow, null, { type: "start" }));
  }

  async resume(runId: string, event: ResumeEvent, expectedRevision: number): Promise<RunSnapshot> {
    return this.#exclusive(runId, expectedRevision, async run => {
      const stage = run.stage;
      if (event.type === "approve" || event.type === "reject") {
        if (stage.phase !== "proposal" || stage.proposal.id !== event.proposalId) {
          throw new Error("Decision does not match the current write proposal");
        }
        if (event.type === "reject") return this.#save(run, { phase: "failed", reason: "Write rejected" });
        return this.#write(run, stage.proposal, stage.checkpoint);
      }
      if (event.type !== "continue") throw new Error("Unsupported Workflow Run event");
      const workflow = await this.#workflow(run.ref);
      if (stage.phase === "submitted") return this.#recover(run, workflow, stage.proposal, stage.checkpoint);
      if (stage.phase === "received") return this.#completeWrite(run, workflow, stage);
      if (stage.phase === "start") return this.#advance(run, workflow, null, { type: "start" });
      if (stage.phase === "waiting" || stage.phase === "proposal") {
        return this.#advance(run, workflow, stage.checkpoint, { type: "continue" });
      }
      return run;
    });
  }

  async #exclusive(runId: string, expectedRevision: number, advance: (run: StoredRun) => Promise<StoredRun>): Promise<RunSnapshot> {
    const initial = this.#load(runId);
    if (initial.revision !== expectedRevision || initial.stage.phase === "succeeded" || initial.stage.phase === "failed") {
      return snapshot(initial);
    }
    // A separate DB lets the OS release the lock on process death without rolling back the Run's write intent.
    // Keep the lock file: removing it could let later callers acquire a different inode for this Run.
    const lock = new Database(join(this.#lockRoot, `${initial.id}.sqlite`));
    try {
      try {
        lock.exec("BEGIN IMMEDIATE");
      } catch (error) {
        if (isBusy(error)) return { ...this.get(runId), busy: true };
        throw error;
      }
      const current = this.#load(runId);
      if (current.revision !== expectedRevision) return snapshot(current);
      return snapshot(await advance(current));
    } finally {
      lock.close();
    }
  }

  async #advance(run: StoredRun, workflow: BoundWorkflow, checkpoint: JsonValue, event: WorkflowEvent): Promise<StoredRun> {
    let next: Stage;
    let active = true;
    try {
      const step = await workflow.advance(object(run.input), json(checkpoint), event, {
        async read(name, raw) {
          if (!active) throw new Error("Workflow step is no longer active");
          const tool = getTool(workflow, name, "read");
          const input = object(raw);
          tool.validate?.(object(input));
          if (tool.authorize && await tool.authorize(object(input)) !== true) throw new Error("Read not authorized");
          if (!active) throw new Error("Workflow step is no longer active");
          return json(await tool.invoke(input, { id: randomUUID() }));
        },
      });
      switch (step.type) {
        case "waiting": next = { phase: "waiting", reason: reason(step.reason), checkpoint: json(step.checkpoint) }; break;
        case "succeeded": next = { phase: "succeeded", result: json(step.result) }; break;
        case "failed": next = { phase: "failed", reason: reason(step.reason) }; break;
        case "write": {
          const tool = writeTool(workflow, step.tool);
          const input = object(step.input);
          tool.validate?.(object(input));
          const nextCheckpoint = json(step.checkpoint);
          const old = run.stage;
          const unchanged = old.phase === "proposal" && old.proposal.tool === step.tool
            && JSON.stringify(old.proposal.input) === JSON.stringify(input)
            && JSON.stringify(old.checkpoint) === JSON.stringify(nextCheckpoint);
          next = {
            phase: "proposal", checkpoint: nextCheckpoint,
            proposal: { id: unchanged ? old.proposal.id : randomUUID(), tool: step.tool, input },
          };
          break;
        }
        default: throw new Error("Unsupported Workflow step");
      }
    } catch {
      next = { phase: "failed", reason: "Workflow step failed or requested an unsupported operation" };
    } finally {
      active = false;
    }
    return this.#save(run, next);
  }

  async #write(run: StoredRun, proposal: WriteProposal, checkpoint: JsonValue): Promise<StoredRun> {
    const workflow = await this.#workflow(run.ref);
    const tool = writeTool(workflow, proposal.tool);
    tool.validate?.(object(proposal.input));
    if (await tool.authorize(object(proposal.input)) !== true) throw new Error("Write not authorized");
    const submitted = this.#save(run, { phase: "submitted", proposal, checkpoint });
    let receipt: JsonValue;
    try {
      receipt = json(await tool.invoke(object(proposal.input), { id: proposal.id }));
    } catch {
      // A transport error cannot establish that the operation did not happen.
      return submitted;
    }
    return this.#recordReceipt(submitted, workflow, proposal, checkpoint, receipt);
  }

  async #recover(run: StoredRun, workflow: BoundWorkflow, proposal: WriteProposal, checkpoint: JsonValue): Promise<StoredRun> {
    const tool = writeTool(workflow, proposal.tool);
    let receipt: JsonValue;
    try {
      const recovered = await tool.recover(object(proposal.input), { id: proposal.id });
      if (recovered.found !== true) return run;
      receipt = json(recovered.result);
    } catch {
      return run;
    }
    return this.#recordReceipt(run, workflow, proposal, checkpoint, receipt);
  }

  async #recordReceipt(run: StoredRun, workflow: BoundWorkflow, proposal: WriteProposal, checkpoint: JsonValue, receipt: JsonValue): Promise<StoredRun> {
    const stage = { phase: "received" as const, proposal, checkpoint, receipt };
    return this.#completeWrite(this.#save(run, stage), workflow, stage);
  }

  #completeWrite(run: StoredRun, workflow: BoundWorkflow, { checkpoint, proposal, receipt }: Extract<Stage, { phase: "received" }>): Promise<StoredRun> {
    return this.#advance(run, workflow, checkpoint, { type: "write-completed", proposalId: proposal.id, result: json(receipt) });
  }
}

function getTool(workflow: BoundWorkflow, name: string, approval: BoundWorkflowTool["approval"]): BoundWorkflowTool {
  const tool = Object.hasOwn(workflow.tools, name) ? workflow.tools[name] : undefined;
  if (!tool || tool.approval !== approval) throw new Error(`Workflow does not declare a ${approval} tool named ${name}`);
  return tool;
}

function writeTool(workflow: BoundWorkflow, name: string) {
  const tool = getTool(workflow, name, "write");
  if (typeof tool.authorize !== "function" || typeof tool.recover !== "function") {
    throw new Error("Workflow write requires live authorization and read-back");
  }
  return { validate: tool.validate?.bind(tool), invoke: tool.invoke.bind(tool), authorize: tool.authorize.bind(tool), recover: tool.recover.bind(tool) };
}
