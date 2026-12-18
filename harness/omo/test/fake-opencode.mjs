#!/usr/bin/env node
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const args = process.argv.slice(2);
let model = "";
let resumeId = "";
for (let i = 0; i < args.length; i += 1) {
	if (args[i] === "--model") model = args[++i] ?? "";
	else if (args[i] === "--session") resumeId = args[++i] ?? "";
}
const prompt = args[args.length - 1] ?? "";

if (prompt.includes("SCENARIO:429")) {
	console.error("429 rate_limit_exceeded retry-after: 9s");
	process.exit(1);
}
if (prompt.includes("SCENARIO:401") || process.env.OPENCODE_TOKEN === "reject-me") {
	console.error("401 unauthorized token expired");
	process.exit(1);
}

const dataHome = process.env.XDG_DATA_HOME || process.cwd();
mkdirSync(dataHome, { recursive: true });
const sid = resumeId || `oc_${createHash("sha256").update(`${Date.now()}:${Math.random()}`).digest("hex").slice(0, 12)}`;
const sessFile = join(dataHome, `${sid}.json`);
const history = existsSync(sessFile) ? JSON.parse(readFileSync(sessFile, "utf8")) : [];
history.push({ prompt, model });
writeFileSync(sessFile, JSON.stringify(history));

const emit = (o) => process.stdout.write(`${JSON.stringify(o)}\n`);
emit({ type: "step_start", sessionID: sid });

const match = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(prompt);
if (match) {
	emit({ type: "reasoning", sessionID: sid, part: { text: "Saving word." } });
	emit({ type: "tool_use", sessionID: sid, part: { id: "tu_1", tool: "bash", state: { status: "running", input: { command: "echo ok" } } } });
	emit({ type: "tool_use", sessionID: sid, part: { id: "tu_1", tool: "bash", state: { status: "completed", output: "ok" } } });
	emit({ type: "text", sessionID: sid, part: { text: "OK" } });
	emit({ type: "step_finish", sessionID: sid, part: { tokens: { input: 10, output: 4, cache: { read: 1, write: 0 } }, cost: 0.001 } });
	process.exit(0);
}

if (/history of bridges|3000-word/i.test(prompt)) {
	const iv = setInterval(() => {
		emit({ type: "text", sessionID: sid, part: { text: "Bridge. " } });
	}, 40);
	process.on("SIGTERM", () => {
		clearInterval(iv);
		process.exit(143);
	});
	setTimeout(() => {
		clearInterval(iv);
		emit({ type: "step_finish", sessionID: sid, part: { tokens: { input: 20, output: 30 } } });
		process.exit(0);
	}, 5000);
} else {
	let remembered = "";
	for (const h of history) {
		const m = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(h.prompt);
		if (m) remembered = m[1];
	}
	const reply = remembered || "none";
	emit({ type: "text", sessionID: sid, part: { text: reply } });
	emit({ type: "step_finish", sessionID: sid, part: { tokens: { input: 12, output: 5 } } });
}
