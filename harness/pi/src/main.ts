// factory adapter for pi (protocol 1, proto/adapter/SPEC.md).
// Reads commands from stdin, drives pi through its SDK, writes events to stdout.

import { createHash } from "node:crypto";
import { mkdirSync, readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";
import {
	type AgentSession,
	type AgentSessionEvent,
	createAgentSession,
	DefaultResourceLoader,
	getAgentDir,
	ModelRuntime,
	SessionManager,
} from "@earendil-works/pi-coding-agent";
import { classifyError, messageText, splitModel, toUsage, toWire, writeBlob } from "./translate.ts";

// stdout belongs to the protocol. Keep the real writer and send everything else
// (pi, extensions, console.*) to stderr, which the runner keeps as a log.
const out = process.stdout.write.bind(process.stdout);
const toErr = process.stderr.write.bind(process.stderr) as typeof process.stdout.write;
process.stdout.write = toErr;
console.log = console.info = console.debug = console.warn = (...a: unknown[]) => console.error(...a);

const MAX_LINE = 16 * 1024 * 1024;
const env = process.env;
const workspace = env.FACTORY_WORKSPACE || process.cwd();
const sessionRoot = env.FACTORY_SESSION_DIR;
const blobDir = env.FACTORY_BLOB_DIR || "";
const credentialFile = env.FACTORY_CREDENTIAL_FILE;
const agentDir = getAgentDir();
if (!sessionRoot) {
	console.error("FACTORY_SESSION_DIR is not set");
	process.exit(2);
}

function emit(ev: Record<string, unknown>): void {
	let line = JSON.stringify(ev);
	if (line.length > MAX_LINE && blobDir) {
		// A huge tool payload goes to a blob instead of breaking the 16 MiB line limit.
		const big = ev as { args?: unknown; result?: unknown };
		for (const k of ["args", "result"] as const) {
			if (big[k] !== undefined) big[k] = writeBlob(blobDir, Buffer.from(JSON.stringify(big[k])), "application/json");
		}
		line = JSON.stringify(big);
	}
	out(`${line}\n`);
}

function wire(v: unknown): unknown {
	try {
		return toWire(v, blobDir);
	} catch (e) {
		return { unserializable: String(e) };
	}
}

// Credentials: with FACTORY_CREDENTIAL_FILE, the keeper's credential ({"access_token": ...})
// is read fresh on every request and used for the provider of the request. Nothing is
// written back: the pod never holds a refresh token. Without it, pi's own auth applies
// (environment keys from granted secrets, or auth.json in the pi agent dir).
function readCredential(): string | undefined {
	try {
		const c = JSON.parse(readFileSync(credentialFile!, "utf8"));
		const t = c?.access_token;
		return typeof t === "string" && t !== "" ? t : undefined;
	} catch {
		return undefined;
	}
}

const credentialStore = {
	async read(_provider: string) {
		const key = readCredential();
		return key ? { type: "api_key" as const, key } : undefined;
	},
	async list() {
		return readCredential() ? [{ providerId: currentProvider, type: "api_key" as const }] : [];
	},
	async modify(provider: string, fn: (c: any) => Promise<any>) {
		const cur = await credentialStore.read(provider);
		await fn(cur);
		return cur;
	},
	async delete() {},
};

let currentProvider = "";
const modelRuntime = await ModelRuntime.create(
	credentialFile ? { credentials: credentialStore as any } : { authPath: join(agentDir, "auth.json") },
);

// One pi session file per session_id, in its own directory under FACTORY_SESSION_DIR.
function sessionManager(sessionId: string): SessionManager {
	const dir = join(sessionRoot!, "pi", createHash("sha256").update(sessionId).digest("hex"));
	mkdirSync(dir, { recursive: true });
	const files = readdirSync(dir)
		.filter((f) => f.endsWith(".jsonl"))
		.map((f) => join(dir, f))
		.sort((a, b) => statSync(b).mtimeMs - statSync(a).mtimeMs);
	return files.length ? SessionManager.open(files[0]!, dir, workspace) : SessionManager.create(workspace, dir);
}

type Turn = {
	turn_id: string;
	session_id: string;
	input?: string;
	model: string;
	instructions?: string;
};

let running: { id: string; aborted: boolean; session?: AgentSession } | undefined;
let turnDone: Promise<void> = Promise.resolve();

async function runTurn(cmd: Turn): Promise<void> {
	const turnId = cmd.turn_id;
	const state = { id: turnId, aborted: false, session: undefined as AgentSession | undefined };
	running = state;
	const end = (outcome: string, extra: Record<string, unknown> = {}) => {
		running = undefined;
		emit({ type: "turn_end", turn_id: turnId, outcome, ...extra });
	};

	const ref = splitModel(cmd.model);
	const model = ref && modelRuntime.getModel(ref.provider, ref.id);
	if (!model) return end("failed", { error: `unknown model ${JSON.stringify(cmd.model)}; pi wants provider/id` });
	currentProvider = model.provider;

	let session: AgentSession;
	try {
		const instructions = cmd.instructions ?? "";
		const loader = new DefaultResourceLoader({
			cwd: workspace,
			agentDir,
			packageCommandOutput: "capture",
			appendSystemPromptOverride: (base) => (instructions ? [...base, instructions] : base),
		});
		await loader.reload();
		({ session } = await createAgentSession({
			cwd: workspace,
			agentDir,
			model,
			modelRuntime,
			resourceLoader: loader,
			sessionManager: sessionManager(cmd.session_id),
		}));
	} catch (e) {
		return end("failed", { error: `pi setup: ${(e as Error).message || e}` });
	}
	state.session = session;
	if (state.aborted) {
		session.dispose();
		return end("aborted");
	}

	// Model names: report the turn's string verbatim while pi runs that model; name
	// another model only when pi really switched.
	const modelName = () => {
		const m = session.model;
		if (!m || (m.provider === model.provider && m.id === model.id)) return cmd.model;
		return `${m.provider}/${m.id}`;
	};
	const snapshot = () => {
		const active = new Set(session.getActiveToolNames());
		const tools = session
			.getAllTools()
			.filter((t) => active.has(t.name))
			.map((t) => ({ name: t.name, description: t.description, parameters: wire(t.parameters) }));
		return { model: modelName(), system_prompt: session.systemPrompt, tools };
	};
	let lastContext = "";
	let step = 0;
	let open = false;
	let finalText = "";
	let lastError: string | undefined;
	const openCalls = new Set<string>();

	const closeCalls = () => {
		for (const id of openCalls) emit({ type: "tool_end", turn_id: turnId, call_id: id, is_error: true });
		openCalls.clear();
	};
	const onEvent = (ev: AgentSessionEvent) => {
		switch (ev.type) {
			case "message_start": {
				if ((ev.message as any).role !== "assistant" || open) return;
				const ctx = snapshot();
				const key = JSON.stringify(ctx);
				if (key !== lastContext) {
					lastContext = key;
					emit({ type: "context", turn_id: turnId, ...ctx });
				}
				step++;
				open = true;
				emit({ type: "step_start", turn_id: turnId, step });
				return;
			}
			case "message_update": {
				if (!open) return;
				const a = ev.assistantMessageEvent as any;
				const channel = a.type === "text_delta" ? "text" : a.type === "thinking_delta" ? "reasoning" : "";
				if (channel && typeof a.delta === "string" && a.delta !== "") {
					emit({ type: "delta", turn_id: turnId, step, channel, text: a.delta });
				}
				return;
			}
			case "tool_execution_start": {
				if (!open) return;
				openCalls.add(ev.toolCallId);
				const e: Record<string, unknown> = { type: "tool_start", turn_id: turnId, step, call_id: ev.toolCallId, name: ev.toolName };
				if (ev.parentToolCallId && openCalls.has(ev.parentToolCallId)) e.parent_call_id = ev.parentToolCallId;
				if (ev.args !== undefined) e.args = wire(ev.args);
				emit(e);
				return;
			}
			case "tool_execution_end": {
				if (!openCalls.delete(ev.toolCallId)) return;
				const e: Record<string, unknown> = { type: "tool_end", turn_id: turnId, call_id: ev.toolCallId, is_error: !!ev.isError };
				if (ev.result !== undefined) e.result = wire(ev.result);
				emit(e);
				return;
			}
			case "turn_end": {
				if (!open) return;
				closeCalls();
				const msg = ev.message as any;
				const { text, reasoning } = messageText(msg);
				const e: Record<string, unknown> = { type: "step_end", turn_id: turnId, step, text, model: JSON.parse(lastContext).model };
				if (reasoning) e.reasoning = reasoning;
				const usage = toUsage(msg?.usage);
				if (usage) e.usage = usage;
				emit(e);
				open = false;
				if (msg?.stopReason === "error") lastError = msg.errorMessage || "model request failed";
				else if (msg?.stopReason !== "aborted") {
					lastError = undefined;
					if (text) finalText = text;
				}
				return;
			}
			case "compaction_start":
				if (!open) emit({ type: "note", turn_id: turnId, kind: "compaction", detail: `started (${ev.reason})` });
				return;
			case "compaction_end":
				if (!open) {
					const detail = ev.errorMessage ? `failed: ${ev.errorMessage}` : ev.aborted ? "aborted" : "done";
					emit({ type: "note", turn_id: turnId, kind: "compaction", detail });
				}
				return;
			case "auto_retry_start":
				if (!open) {
					emit({ type: "note", turn_id: turnId, kind: "retry", detail: `attempt ${ev.attempt}/${ev.maxAttempts} in ${ev.delayMs} ms: ${ev.errorMessage}` });
				}
				return;
		}
	};
	session.subscribe(onEvent);

	let thrown: string | undefined;
	try {
		await session.prompt(cmd.input ?? "");
		await session.waitForIdle();
	} catch (e) {
		thrown = (e as Error).message || String(e);
	}
	if (open) {
		// pi ended without its turn_end (it threw mid-step). Close the step.
		closeCalls();
		emit({ type: "step_end", turn_id: turnId, step });
		open = false;
	}
	session.dispose();

	if (state.aborted) return end("aborted");
	const err = thrown ?? lastError;
	if (err !== undefined) {
		console.error(`turn ${turnId}: ${err}`);
		// The credential store re-reads FACTORY_CREDENTIAL_FILE on every request, so an auth
		// error here already comes after a fresh read (SPEC §4, auth_required).
		const c = classifyError(err);
		if (c.outcome === "limited") return end("limited", c.retryAfterS === undefined ? {} : { retry_after_s: c.retryAfterS });
		if (c.outcome === "auth_required") return end("auth_required");
		return end("failed", { error: err });
	}
	if (step === 0) return end("failed", { error: "pi ran no model step" });
	return end("completed", { final_text: finalText });
}

function handle(line: string): void {
	let cmd: any;
	try {
		cmd = JSON.parse(line);
	} catch {
		console.error("ignoring a line that is not JSON");
		return;
	}
	if (cmd?.type === "abort") {
		if (running && running.id === cmd.turn_id && !running.aborted) {
			running.aborted = true;
			void running.session?.abort();
		}
		return;
	}
	if (cmd?.type === "turn") {
		if (running) {
			console.error(`ignoring turn ${cmd.turn_id}: turn ${running.id} is running`);
			return;
		}
		if (typeof cmd.turn_id !== "string" || typeof cmd.session_id !== "string" || typeof cmd.model !== "string") {
			console.error("ignoring a turn without turn_id, session_id or model");
			return;
		}
		turnDone = runTurn(cmd as Turn).catch((e) => {
			console.error("turn crashed:", e);
			if (running?.id === cmd.turn_id) {
				running = undefined;
				emit({ type: "turn_end", turn_id: cmd.turn_id, outcome: "failed", error: String((e as Error)?.message || e) });
			}
		});
		return;
	}
	console.error(`ignoring command type ${JSON.stringify(cmd?.type)}`);
}

emit({ type: "ready", protocol: 1 });
const rl = createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (l) => {
	if (l.trim() !== "") handle(l);
});
rl.on("close", async () => {
	if (running) {
		running.aborted = true;
		void running.session?.abort();
	}
	await turnDone;
	await modelRuntime.settleCredentialWrites();
	out("", () => process.exit(0));
});
