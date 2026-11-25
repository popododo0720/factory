// Pure helpers that turn pi values into protocol 1 values (proto/adapter/SPEC.md).
// No I/O except writeBlob, which writes into FACTORY_BLOB_DIR.

import { createHash } from "node:crypto";
import { writeFileSync } from "node:fs";
import { join } from "node:path";

const MAX_INT = Number.MAX_SAFE_INTEGER; // 2^53-1, SPEC §2

export type Usage = {
	input: number;
	output: number;
	cache_read?: number;
	cache_write?: number;
	cost_usd?: number;
};

export type Outcome = "failed" | "limited" | "auth_required";

function count(n: unknown): number | undefined {
	if (typeof n !== "number" || !Number.isFinite(n) || n < 0) return undefined;
	return Math.min(Math.trunc(n), MAX_INT);
}

// pi Usage -> protocol usage. input and output are required; the rest only when known.
export function toUsage(u: any): Usage | undefined {
	if (!u || typeof u !== "object") return undefined;
	const input = count(u.input);
	const output = count(u.output);
	if (input === undefined || output === undefined) return undefined;
	const out: Usage = { input, output };
	const cr = count(u.cacheRead);
	const cw = count(u.cacheWrite);
	if (cr !== undefined) out.cache_read = cr;
	if (cw !== undefined) out.cache_write = cw;
	const cost = u.cost?.total;
	if (typeof cost === "number" && Number.isFinite(cost) && cost >= 0) out.cost_usd = cost === 0 ? 0 : cost;
	return out;
}

// Split "provider/id" at the first slash: ids may contain slashes (openrouter).
export function splitModel(model: string): { provider: string; id: string } | undefined {
	const i = model.indexOf("/");
	if (i <= 0 || i === model.length - 1) return undefined;
	return { provider: model.slice(0, i), id: model.slice(i + 1) };
}

// Text and reasoning of an assistant message.
export function messageText(msg: any): { text: string; reasoning: string } {
	let text = "";
	let reasoning = "";
	for (const c of Array.isArray(msg?.content) ? msg.content : []) {
		if (c?.type === "text" && typeof c.text === "string") text += c.text;
		else if (c?.type === "thinking" && typeof c.thinking === "string") reasoning += c.thinking;
	}
	return { text, reasoning };
}

// Classify a failed request. pi has no typed error for limits or auth (rationale §8.6),
// so this matches provider error text. Order matters: auth before limit, because some
// providers say "quota" in auth errors only rarely, while 401/403 are unambiguous.
export function classifyError(message: string): { outcome: Outcome; retryAfterS?: number } {
	const m = message.toLowerCase();
	if (
		/\b(401|403)\b/.test(m) ||
		/no api key found|invalid (x-)?api[ -]key|authentication[_ ]error|unauthori[sz]ed|oauth token (has )?expired|token (has )?expired|invalid bearer|permission[_ ]denied|invalid_grant/.test(m)
	) {
		return { outcome: "auth_required" };
	}
	if (/\b429\b/.test(m) || /rate[_ ]limit|usage limit|quota|too many requests|overloaded_error|resource[_ ]exhausted/.test(m)) {
		const r = /retry[- ]after[^0-9]{0,8}(\d+)/.exec(m) ?? /try again in (\d+) ?s/.exec(m);
		const s = r ? count(Number(r[1])) : undefined;
		return s === undefined ? { outcome: "limited" } : { outcome: "limited", retryAfterS: s };
	}
	return { outcome: "failed" };
}

const EXT: Record<string, string> = {
	"image/png": "png",
	"image/jpeg": "jpg",
	"image/gif": "gif",
	"image/webp": "webp",
	"application/json": "json",
};

export function writeBlob(dir: string, data: Buffer, mediaType: string): { blob_file: string; media_type: string } {
	const hash = createHash("sha256").update(data).digest("hex").slice(0, 32);
	const name = `${hash}.${EXT[mediaType] ?? "bin"}`;
	writeFileSync(join(dir, name), data, { mode: 0o600 });
	return { blob_file: name, media_type: mediaType };
}

function isBlobShape(v: any): boolean {
	if (!v || typeof v !== "object" || Array.isArray(v)) return false;
	const keys = Object.keys(v);
	return keys.length === 2 && keys.includes("blob_file") && keys.includes("media_type");
}

// Rewrite tool data for an event (SPEC §5): base64 images go to FACTORY_BLOB_DIR and are
// replaced by blob references; an object that only looks like a reference is wrapped so it
// passes through as data. undefined becomes absent, as JSON.stringify would do.
export function toWire(v: any, blobDir: string): any {
	if (Array.isArray(v)) return v.map((x) => (x === undefined ? null : toWire(x, blobDir)));
	if (!v || typeof v !== "object") return v;
	if (isBlobShape(v)) return { data: v };
	if (v.type === "image" && typeof v.data === "string" && typeof v.mimeType === "string" && v.mimeType !== "") {
		const ref = writeBlob(blobDir, Buffer.from(v.data, "base64"), v.mimeType);
		const rest: Record<string, any> = {};
		for (const [k, x] of Object.entries(v)) if (k !== "data" && x !== undefined) rest[k] = toWire(x, blobDir);
		return { ...rest, data: ref };
	}
	const out: Record<string, any> = {};
	for (const [k, x] of Object.entries(v)) if (x !== undefined) out[k] = toWire(x, blobDir);
	return out;
}
