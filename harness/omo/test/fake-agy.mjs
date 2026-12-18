#!/usr/bin/env node
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const args = process.argv.slice(2);
let model = "";
let resumeId = "";
for (let i = 0; i < args.length; i += 1) {
	if (args[i] === "--model") model = args[++i] ?? "";
	else if (args[i] === "--conversation") resumeId = args[++i] ?? "";
}
const prompt = args[args.length - 1] ?? "";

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
