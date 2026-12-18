import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";

export const MAX_LINE = 16 * 1024 * 1024;
const MAX_INT = Number.MAX_SAFE_INTEGER;

const EXT = {
	"image/png": "png",
	"image/jpeg": "jpg",
	"image/gif": "gif",
	"image/webp": "webp",
	"application/json": "json",
	"text/plain": "txt",
};

const fits = (line) => Buffer.byteLength(line, "utf8") + 1 <= MAX_LINE;

export function writeBlob(blobDir, data, mediaType = "application/octet-stream") {
	const buf = Buffer.isBuffer(data) ? data : Buffer.from(String(data), "utf8");
	const hash = createHash("sha256").update(buf).digest("hex").slice(0, 32);
	const name = `${hash}.${EXT[mediaType] ?? "bin"}`;
	mkdirSync(blobDir, { recursive: true });
	const tmp = join(blobDir, `${name}.${process.pid}.${Date.now()}.tmp`);
	writeFileSync(tmp, buf, { mode: 0o600 });
	renameSync(tmp, join(blobDir, name));
	return { blob_file: name, media_type: mediaType };
}

function isBlobShape(obj) {
	const keys = Object.keys(obj);
	return keys.length === 2 && keys.includes("blob_file") && keys.includes("media_type");
}

const kept = (x) => x !== undefined && typeof x !== "function" && typeof x !== "symbol";

export function sanitizeWire(value, blobDir = "") {
	if (value === null || typeof value === "boolean" || typeof value === "string") return value;
	if (typeof value === "number") return Number.isFinite(value) ? value : String(value);
	if (typeof value === "bigint") return value.toString();
	if (!kept(value)) return undefined;
	if (Buffer.isBuffer(value)) {
		return blobDir ? writeBlob(blobDir, value, "application/octet-stream") : value.toString("base64");
	}
	if (Array.isArray(value)) {
		return value.map((item) => (kept(item) ? sanitizeWire(item, blobDir) : null));
	}
	if (value.type === "image" && typeof value.data === "string" && typeof value.mimeType === "string" && value.mimeType && blobDir) {
		const ref = writeBlob(blobDir, Buffer.from(value.data, "base64"), value.mimeType);
		const copy = {};
		for (const [k, v] of Object.entries(value)) {
			if (k !== "data" && kept(v)) copy[k] = sanitizeWire(v, blobDir);
		}
		copy.data = ref;
		return copy;
	}
	const out = {};
	for (const [k, v] of Object.entries(value)) {
		if (!kept(v)) continue;
		const sv = sanitizeWire(v, blobDir);
		if (sv !== undefined) out[k] = sv;
	}
	return isBlobShape(out) ? { entries: Object.entries(out) } : out;
}

function nonNegInt(v) {
	if (typeof v !== "number" || !Number.isFinite(v) || v < 0) return undefined;
	return Math.min(Math.trunc(v), MAX_INT);
}

export function normalizeUsage(u) {
	if (!u || typeof u !== "object") return undefined;
	const input = nonNegInt(u.input ?? u.input_tokens ?? u.prompt_tokens);
	const output = nonNegInt(u.output ?? u.output_tokens ?? u.completion_tokens);
	if (input === undefined || output === undefined) return undefined;
	const out = { input, output };
	const cr = nonNegInt(u.cache_read ?? u.cache_read_input_tokens ?? u.cached_input_tokens);
	const cw = nonNegInt(u.cache_write ?? u.cache_creation_input_tokens);
	if (cr !== undefined) out.cache_read = cr;
	if (cw !== undefined) out.cache_write = cw;
	const cost = u.cost_usd ?? u.total_cost_usd;
	if (typeof cost === "number" && Number.isFinite(cost) && cost >= 0) {
		out.cost_usd = cost === 0 ? 0 : cost;
	}
	return out;
}

export function readCredentialFile(env = process.env) {
	const file = env.FACTORY_CREDENTIAL_FILE?.trim();
	if (!file) return null;
	try {
		const parsed = JSON.parse(readFileSync(file, "utf8"));
		return parsed && typeof parsed === "object" && !Array.isArray(parsed) ? parsed : null;
	} catch {
		return null;
	}
}

export class SessionStore {
	constructor(sessionDir, namespace) {
		this.dir = join(sessionDir, namespace);
		mkdirSync(this.dir, { recursive: true });
	}

	pathFor(sessionId) {
		const hex = createHash("sha256").update(sessionId).digest("hex");
		return join(this.dir, `${hex}.json`);
	}

	get(sessionId) {
		const p = this.pathFor(sessionId);
		if (!existsSync(p)) return undefined;
		try {
			const data = JSON.parse(readFileSync(p, "utf8"));
			return typeof data?.backend_session_id === "string" && data.backend_session_id ? data.backend_session_id : undefined;
		} catch {
			return undefined;
		}
	}

	set(sessionId, backendId) {
		if (!backendId) return;
		mkdirSync(this.dir, { recursive: true });
		const target = this.pathFor(sessionId);
		const tmp = `${target}.${process.pid}.${Date.now()}.tmp`;
		writeFileSync(tmp, `${JSON.stringify({ session_id: sessionId, backend_session_id: backendId })}\n`, { mode: 0o600 });
		renameSync(tmp, target);
	}
}

export function classifyFailure(text, exitCode = 1) {
	const raw = String(text ?? "").trim();
	const msg = raw || `process exited with code ${exitCode}`;

	const retryMatch = /(?:retry[-_ ]?after[:\s]+|try again in\s+|reset(?:s)? in\s+)(\d+)\s*(?:s|sec|secs|second|seconds)?\b/i.exec(msg);
	if (
		/\b429\b/.test(msg) ||
		/rate[-_ ]?limit(?:ed|_error|_exceeded)?|too many requests|usage_limit_reached|insufficient_quota|quota exceeded|resource_exhausted|overloaded_error/i.test(msg)
	) {
		const res = { outcome: "limited", error: msg };
		if (retryMatch) {
			const s = Number(retryMatch[1]);
			if (Number.isSafeInteger(s) && s >= 0) res.retry_after_s = s;
		}
		return res;
	}

	if (
		/\b(?:401|403)\b/.test(msg) ||
		/authentication_error|invalid_api_key|unauthorized|unauthenticated|token(?:s)? (?:has |have )?expired|expired token|not logged in|login required|please run .*login|auth(?:entication)? (?:failed|required|error)/i.test(msg)
	) {
		return { outcome: "auth_required", error: msg };
	}

	return { outcome: "failed", error: msg };
}

export function spawnGroup(bin, args, opts = {}) {
	const child = spawn(bin, args, {
		cwd: opts.cwd,
		env: opts.env,
		stdio: [opts.stdin ?? "pipe", "pipe", opts.stderr ?? "pipe"],
		detached: true,
	});
	return child;
}

export function killGroup(child, graceMs = 2000) {
	return new Promise((resolve) => {
		if (!child || child.exitCode !== null || child.signalCode !== null) {
			resolve();
			return;
		}
		let done = false;
		let killTimer = null;
		const finish = () => {
			if (done) return;
			done = true;
			if (killTimer) clearTimeout(killTimer);
			resolve();
		};
		child.once("close", finish);
		const target = child.pid ? -child.pid : undefined;
		try {
			if (target !== undefined) process.kill(target, "SIGTERM");
			else child.kill("SIGTERM");
		} catch {
			finish();
			return;
		}
		killTimer = setTimeout(() => {
			if (done) return;
			try {
				if (target !== undefined) process.kill(target, "SIGKILL");
				else child.kill("SIGKILL");
			} catch {}
			setTimeout(finish, 250).unref?.();
		}, graceMs);
		killTimer.unref?.();
	});
}

export class TurnEmitter {
	constructor(turnId, writeEvent, blobDir = "") {
		this.turnId = turnId;
		this.writeEvent = writeEvent;
		this.blobDir = blobDir;
		this.contextSent = false;
		this.stepCount = 0;
		this.openStep = 0;
		this.callSeq = 0;
		this.openCalls = new Set();
		this.ended = false;
		this.lastModel = "";
	}

	emitRaw(ev) {
		return this.writeEvent({ ...ev, turn_id: this.turnId });
	}

	context({ model, system_prompt, tools }) {
		if (this.ended || this.openStep !== 0) return;
		this.lastModel = model;
		this.contextSent = true;
		const ev = { type: "context", model };
		if (typeof system_prompt === "string" && system_prompt !== "") ev.system_prompt = system_prompt;
		if (Array.isArray(tools) && tools.length > 0) ev.tools = tools;
		this.emitRaw(ev);
	}

	startStep() {
		if (this.ended || this.openStep !== 0) return this.openStep;
		this.stepCount += 1;
		this.openStep = this.stepCount;
		this.emitRaw({ type: "step_start", step: this.openStep });
		return this.openStep;
	}

	delta(channel, text) {
		if (this.ended || typeof text !== "string" || text.length === 0) return;
		if (this.openStep === 0) this.startStep();
		this.emitRaw({
			type: "delta",
			step: this.openStep,
			channel: channel === "reasoning" ? "reasoning" : "text",
			text,
		});
	}

	toolStart(name, args) {
		if (this.ended) return "";
		if (this.openStep === 0) this.startStep();
		this.callSeq += 1;
		const callId = `c${this.callSeq}`;
		this.openCalls.add(callId);
		const ev = {
			type: "tool_start",
			step: this.openStep,
			call_id: callId,
			name: name || "tool",
		};
		if (args !== undefined) {
			const safeArgs = sanitizeWire(args, this.blobDir);
			if (safeArgs !== undefined) ev.args = safeArgs;
		}
		this.emitRaw(ev);
		return callId;
	}

	toolEnd(callId, result, isError = false) {
		if (this.ended || !callId || !this.openCalls.has(callId)) return;
		this.openCalls.delete(callId);
		const ev = { type: "tool_end", call_id: callId };
		if (result !== undefined) {
			const safeResult = sanitizeWire(result, this.blobDir);
			if (safeResult !== undefined) ev.result = safeResult;
		}
		if (isError) ev.is_error = true;
		this.emitRaw(ev);
	}

	endStep({ text, reasoning, usage, model } = {}) {
		if (this.ended || this.openStep === 0) return;
		for (const callId of [...this.openCalls]) {
			this.toolEnd(callId, { error: "tool did not finish before step end" }, true);
		}
		const ev = { type: "step_end", step: this.openStep };
		if (typeof text === "string" && text !== "") ev.text = text;
		if (typeof reasoning === "string" && reasoning !== "") ev.reasoning = reasoning;
		const normUsage = normalizeUsage(usage);
		if (normUsage) ev.usage = normUsage;
		if (typeof model === "string" && model !== "" && (!this.lastModel || model === this.lastModel)) {
			ev.model = model;
		}
		this.emitRaw(ev);
		this.openStep = 0;
	}

	note(kind, detail) {
		if (this.ended) return;
		const ev = { type: "note", kind: kind === "retry" ? "retry" : "compaction" };
		if (typeof detail === "string" && detail !== "") ev.detail = detail;
		this.emitRaw(ev);
	}

	endTurn(outcome, extra = {}) {
		if (this.ended) return;
		if (outcome !== "aborted") {
			for (const callId of [...this.openCalls]) {
				this.toolEnd(callId, { error: "tool did not finish before turn end" }, outcome !== "completed");
			}
			if (this.openStep !== 0) {
				this.endStep({ text: typeof extra.final_text === "string" ? extra.final_text : undefined, model: this.lastModel });
			}
		}
		this.ended = true;
		const ev = { type: "turn_end", outcome };
		if (typeof extra.final_text === "string" && extra.final_text !== "") ev.final_text = extra.final_text;
		if (outcome === "failed") {
			ev.error = typeof extra.error === "string" && extra.error.trim() ? extra.error : "turn failed";
		} else if (typeof extra.error === "string" && extra.error.trim()) {
			ev.error = extra.error;
		}
		if (outcome === "limited" && Number.isSafeInteger(extra.retry_after_s) && extra.retry_after_s >= 0) {
			ev.retry_after_s = extra.retry_after_s;
		}
		if (this.emitRaw(ev)) return;
		const why = typeof ev.error === "string" ? ev.error : `${outcome} turn_end`;
		const cut = why.slice(0, 4096).replace(/[\ud800-\udbff]$/, "");
		this.emitRaw({ type: "turn_end", outcome: "failed", error: `[cut: line over 16 MiB] ${cut}` });
	}
}

export async function runAdapter(handler) {
	const rawOut = process.stdout.write.bind(process.stdout);
	const toErr = process.stderr.write.bind(process.stderr);
	process.stdout.write = toErr;
	console.log = console.info = console.debug = console.warn = (...a) => console.error(...a);

	const env = process.env;
	const sessionRoot = env.FACTORY_SESSION_DIR;
	if (!sessionRoot) {
		console.error("FACTORY_SESSION_DIR is not set");
		process.exit(2);
	}
	const blobDir = env.FACTORY_BLOB_DIR || "";
	const workspace = env.FACTORY_WORKSPACE || process.cwd();

	const emit = (ev) => {
		let line = JSON.stringify(ev);
		if (!fits(line) && blobDir) {
			for (const k of ["args", "result"]) {
				if (ev[k] !== undefined) ev[k] = writeBlob(blobDir, Buffer.from(JSON.stringify(ev[k])), "application/json");
			}
			line = JSON.stringify(ev);
		}
		if (!fits(line)) return false;
		rawOut(`${line}\n`);
		return true;
	};

	emit({ type: "ready", protocol: 1 });

	let current = null;
	let chain = Promise.resolve();

	const enqueueTurn = (cmd) => {
		chain = chain.then(async () => {
			const ac = new AbortController();
			current = { turnId: cmd.turn_id, controller: ac };
			const emitter = new TurnEmitter(cmd.turn_id, emit, blobDir);
			try {
				await handler(cmd, emitter, {
					env,
					workspace,
					sessionRoot,
					blobDir,
					signal: ac.signal,
				});
				if (!emitter.ended) {
					emitter.endTurn(ac.signal.aborted ? "aborted" : "failed", ac.signal.aborted ? {} : { error: "adapter finished without turn_end" });
				}
			} catch (err) {
				if (!emitter.ended) {
					if (ac.signal.aborted) {
						emitter.endTurn("aborted");
					} else {
						const info = classifyFailure(err?.message ?? String(err), 1);
						emitter.endTurn(info.outcome, info);
					}
				}
			} finally {
				current = null;
			}
		});
	};

	const rl = createInterface({ input: process.stdin, crlfDelay: Infinity });
	for await (const rawLine of rl) {
		const trimmed = rawLine.trim();
		if (!trimmed) continue;
		let cmd;
		try {
			cmd = JSON.parse(trimmed);
		} catch (err) {
			console.error(`invalid command JSON: ${err?.message ?? err}`);
			continue;
		}
		if (cmd?.type === "turn") {
			enqueueTurn(cmd);
		} else if (cmd?.type === "abort") {
			if (current && current.turnId === cmd.turn_id) {
				current.controller.abort();
			}
		}
	}

	if (current) current.controller.abort();
	await chain;
	await new Promise((resolve) => rawOut("", resolve));
	process.exit(0);
}
