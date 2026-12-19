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
	ModelRuntime,
	SessionManager,
} from "@earendil-works/pi-coding-agent";
import { ensureOpenAICompatModels } from "./openai_compat.ts";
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
if (!sessionRoot) {
	console.error("FACTORY_SESSION_DIR is not set");
	process.exit(2);
}
const agentDir = env.PI_CODING_AGENT_DIR?.trim() || join(sessionRoot, "pi-agent");
env.PI_CODING_AGENT_DIR = agentDir;

const fits = (line: string) => Buffer.byteLength(line, "utf8") + 1 <= MAX_LINE;

// Write one event. A tool payload that would break the 16 MiB line limit (SPEC §2) moves
// to a blob. Returns false, writing nothing, when the line still does not fit.
function emit(ev: Record<string, unknown>): boolean {
	let line = JSON.stringify(ev);
	if (!fits(line) && blobDir) {
		for (const k of ["args", "result"]) {
			if (ev[k] !== undefined) ev[k] = writeBlob(blobDir, Buffer.from(JSON.stringify(ev[k])), "application/json");
		}
		line = JSON.stringify(ev);
	}
	if (!fits(line)) return false;
	out(`${line}\n`);
	return true;
}

// Every turn gets exactly one turn_end (SPEC turn.end), so this one cannot be refused for
// size. Ids are at most 128 bytes (SPEC §3), so only final_text or error can push it past
// 16 MiB; then the turn ends failed with the error cut short, which always fits.
function endTurn(turnId: string, outcome: string, extra: Record<string, unknown>): void {
	if (emit({ type: "turn_end", turn_id: turnId, outcome, ...extra })) return;
	const why = typeof extra.error === "string" ? extra.error : `${outcome} turn_end`;
	const cut = why.slice(0, 4096).replace(/[\ud800-\udbff]$/, ""); // no half of a surrogate pair
	emit({ type: "turn_end", turn_id: turnId, outcome: "failed", error: `[cut: line over 16 MiB] ${cut}` });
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
		for (const k of ["access_token", "api_key", "token"] as const) {
			const t = c?.[k];
			if (typeof t === "string" && t !== "") return t;
		}
		return undefined;
	} catch {
		return undefined;
	}
}

let lastServed: string | undefined; // the token handed to the latest request

const credentialStore = {
	async read(_provider: string) {
		const key = readCredential();
		lastServed = key;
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

ensureOpenAICompatModels(agentDir, env);

let currentProvider = "";
const modelRuntime = await ModelRuntime.create(
	credentialFile
		? { credentials: credentialStore as any, modelsPath: join(agentDir, "models.json") }
		: { authPath: join(agentDir, "auth.json"), modelsPath: join(agentDir, "models.json") },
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
		endTurn(turnId, outcome, extra);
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

	// A request rejected for auth while the keeper rotated the credential file used the old
	// token. Retry it with the new one through pi's own retry (the failed request only; tools
	// that ran are not repeated) instead of reporting auth_required (SPEC §4). pi has no public
	// hook for this; the guard fails the turn loudly if a pi upgrade renames the method.
	const internals = session as unknown as { _isRetryableError?: (m: any) => boolean };
	const isRetryable = internals._isRetryableError?.bind(session);
	if (!isRetryable) {
		session.dispose();
		return end("failed", { error: "pi internals changed: AgentSession._isRetryableError is missing" });
	}
	internals._isRetryableError = (m: any) =>
		isRetryable(m) ||
		(!!credentialFile &&
			m?.stopReason === "error" &&
			classifyError(m.errorMessage ?? "").outcome === "auth_required" &&
			readCredential() !== undefined &&
			readCredential() !== lastServed);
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
	// A line that cannot fit in 16 MiB ends the turn failed; nothing after it is reported.
	let tooBig: string | undefined;
	// pi's tool call ids come from the model and may repeat across steps; call_id must be
	// unique in a turn (tool.pair), so the adapter numbers calls itself.
	const callIds = new Map<string, string>();
	let calls = 0;

	const closeCalls = () => {
		for (const id of callIds.values()) emit({ type: "tool_end", turn_id: turnId, call_id: id, is_error: true });
		callIds.clear();
	};
	const closeStep = () => {
		if (!open) return;
		closeCalls();
		emit({ type: "step_end", turn_id: turnId, step });
		open = false;
	};
	const fail = (what: string) => {
		tooBig = `${what} does not fit in a 16 MiB line`;
		closeStep();
		void session.abort();
	};
	const onEvent = (ev: AgentSessionEvent) => {
		if (tooBig) return;
		switch (ev.type) {
			case "message_start": {
				if ((ev.message as any).role !== "assistant" || open) return;
				const ctx = snapshot();
				const key = JSON.stringify(ctx);
				if (key !== lastContext) {
					if (!emit({ type: "context", turn_id: turnId, ...ctx })) return fail("context");
					lastContext = key;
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
				if (!open || callIds.has(ev.toolCallId)) return;
				const id = `c${++calls}`;
				const e: Record<string, unknown> = { type: "tool_start", turn_id: turnId, step, call_id: id, name: ev.toolName };
				const parent = ev.parentToolCallId && callIds.get(ev.parentToolCallId);
				if (parent) e.parent_call_id = parent;
				if (ev.args !== undefined) e.args = wire(ev.args);
				if (!emit(e)) return fail("tool_start");
				callIds.set(ev.toolCallId, id);
				return;
			}
			case "tool_execution_end": {
				const id = callIds.get(ev.toolCallId);
				if (!id) return;
				const e: Record<string, unknown> = { type: "tool_end", turn_id: turnId, call_id: id, is_error: !!ev.isError };
				if (ev.result !== undefined) e.result = wire(ev.result);
				if (!emit(e)) return fail("tool_end"); // fail() closes the call with a bare tool_end
				callIds.delete(ev.toolCallId);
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
				if (!emit(e)) return fail("step_end");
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
	closeStep(); // pi ended without its turn_end (it threw mid-step)
	session.dispose();

	if (tooBig) return end("failed", { error: tooBig });
	if (state.aborted) return end("aborted");
	const err = thrown ?? lastError;
	if (err !== undefined) {
		console.error(`turn ${turnId}: ${err}`);
		// The credential store re-reads FACTORY_CREDENTIAL_FILE on every request, so an auth
		// error here already comes after a fresh read (SPEC §4, auth_required).
		const c = classifyError(err);
		if (c.outcome === "limited") return end("limited");
		if (c.outcome === "auth_required") {
			// auth_required only when the credential now in the file is the one that was
			// rejected (SPEC §4). A newer token that pi did not retry (retries off or used up)
			// is unverified: report failed so the turn can be sent again.
			if (credentialFile && !thrown && readCredential() !== undefined && readCredential() !== lastServed) {
				return end("failed", { error: `credential rotated after the request was rejected; not retried: ${err}` });
			}
			return end("auth_required");
		}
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
				endTurn(cmd.turn_id, "failed", { error: String((e as Error)?.message || e) });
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
