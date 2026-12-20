#!/usr/bin/env node
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const args = process.argv.slice(2);
let model = "";
let resumeId = "";
let settings = "";
let prompt;
const extra = [];
for (let i = 0; i < args.length; i += 1) {
	const a = args[i];
	if (a === "--model") model = args[++i] ?? "";
	else if (a === "--conversation") resumeId = args[++i] ?? "";
	else if (a === "--settings") {
		if (i + 1 >= args.length) {
			console.error("Error: --settings requires a JSON argument");
			process.exit(1);
		}
		settings = args[++i];
	} else if (a === "--output-format") i += 1;
	else if (a === "--dangerously-skip-permissions" || a === "--no-server") continue;
	else if (a === "--print") {
		if (i + 1 >= args.length) {
			console.error("Error: --print requires a prompt argument");
			process.exit(1);
		}
		prompt = args[++i];
	} else if (a.startsWith("--print=")) {
		prompt = a.slice("--print=".length);
	} else {
		extra.push(a);
	}
}
if (prompt === undefined) {
	console.error("Error: --print is required");
	process.exit(1);
}
if (extra.length > 0) {
	console.error(
		`Error: --print took ${JSON.stringify(prompt)} as its prompt, so the intended prompt was left as an argument and ignored.`,
	);
	process.exit(1);
}

if (prompt.includes("SCENARIO:429")) {
	console.error("429 resource_exhausted retry-after: 18s");
	process.exit(1);
}
if (prompt.includes("SCENARIO:401") || process.env.ANTIGRAVITY_ACCESS_TOKEN === "reject-me") {
	console.error("401 unauthenticated token expired");
	process.exit(1);
}

const agyHome = process.env.AGY_HOME || process.cwd();
mkdirSync(agyHome, { recursive: true });
const cid = resumeId || `conv_${createHash("sha256").update(`${Date.now()}:${Math.random()}`).digest("hex").slice(0, 12)}`;
const sessFile = join(agyHome, `${cid}.json`);
const history = existsSync(sessFile) ? JSON.parse(readFileSync(sessFile, "utf8")) : [];
history.push({ prompt, model });
writeFileSync(sessFile, JSON.stringify(history));

const emit = (o) => process.stdout.write(`${JSON.stringify(o)}\n`);
emit({ type: "step_start", conversation_id: cid });

if (prompt.includes("SCENARIO:CHECK_GEMINI_API_KEY")) {
	if (settings !== '{"modelProvider":"gemini"}' || !process.env.GEMINI_API_KEY || process.env.ANTIGRAVITY_ACCESS_TOKEN) {
		console.error(`bad gemini api key setup: settings=${settings}`);
		process.exit(1);
	}
	emit({ type: "delta", channel: "text", text: "GEMINI_API_KEY_OK", conversation_id: cid });
	emit({ type: "result", outcome: "completed", result: "GEMINI_API_KEY_OK", conversation_id: cid, usage: { input: 5, output: 2 } });
	process.exit(0);
}

if (prompt.includes("SCENARIO:CHECK_OAUTH")) {
	if (settings !== "" || !process.env.ANTIGRAVITY_ACCESS_TOKEN) {
		console.error(`bad oauth setup: settings=${settings}`);
		process.exit(1);
	}
	emit({ type: "delta", channel: "text", text: "OAUTH_OK", conversation_id: cid });
	emit({ type: "result", outcome: "completed", result: "OAUTH_OK", conversation_id: cid, usage: { input: 5, output: 2 } });
	process.exit(0);
}

const match = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(prompt);
if (match) {
	emit({ type: "delta", channel: "reasoning", text: "Saving word.", conversation_id: cid });
	emit({ type: "tool_call", call_id: "tc_1", name: "shell", args: { cmd: "echo ok" }, conversation_id: cid });
	emit({ type: "tool_result", call_id: "tc_1", result: "ok", conversation_id: cid });
	emit({ type: "delta", channel: "text", text: "OK", conversation_id: cid });
	emit({ type: "result", outcome: "completed", result: "OK", conversation_id: cid, usage: { input: 9, output: 3 } });
	process.exit(0);
}

if (/history of bridges|3000-word/i.test(prompt)) {
	const iv = setInterval(() => {
		emit({ type: "delta", channel: "text", text: "Bridge chunk. ", conversation_id: cid });
	}, 40);
	process.on("SIGTERM", () => {
		clearInterval(iv);
		process.exit(143);
	});
	setTimeout(() => {
		clearInterval(iv);
		emit({ type: "result", outcome: "completed", result: "Done", conversation_id: cid });
		process.exit(0);
	}, 5000);
} else {
	let remembered = "";
	for (const h of history) {
		const m = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(h.prompt);
		if (m) remembered = m[1];
	}
	const reply = remembered || "none";
	emit({ type: "delta", channel: "text", text: reply, conversation_id: cid });
	emit({ type: "result", outcome: "completed", result: reply, conversation_id: cid, usage: { input: 11, output: 4 } });
}
