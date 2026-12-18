#!/usr/bin/env node
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const args = process.argv.slice(2);
const isResume = args[0] === "exec" && args[1] === "resume";
let model = "";
for (let i = 0; i < args.length; i += 1) {
	if (args[i] === "--model") model = args[++i] ?? "";
}
const resumeId = isResume && args.length >= 2 ? args[args.length - 2] : "";
const input = readFileSync(0, "utf8");

if (input.includes("SCENARIO:429")) {
	console.error("429 usage_limit_reached try again in 22s");
	process.exit(1);
}

const codexHome = process.env.CODEX_HOME || process.cwd();
const authFile = join(codexHome, "auth.json");
let token = "";
if (existsSync(authFile)) {
	try {
		token = JSON.parse(readFileSync(authFile, "utf8"))?.tokens?.access_token ?? "";
	} catch {}
}
if (input.includes("SCENARIO:401") || token === "reject-me") {
	console.error("401 unauthorized token expired");
	process.exit(1);
}

const storeDir = join(codexHome, "threads");
mkdirSync(storeDir, { recursive: true });
const tid = resumeId || `th_${createHash("sha256").update(`${Date.now()}:${Math.random()}`).digest("hex").slice(0, 12)}`;
const sessFile = join(storeDir, `${tid}.json`);
const history = existsSync(sessFile) ? JSON.parse(readFileSync(sessFile, "utf8")) : [];
history.push({ input, model });
writeFileSync(sessFile, JSON.stringify(history));

const emit = (o) => process.stdout.write(`${JSON.stringify(o)}\n`);
emit({ type: "thread.started", thread_id: tid });
emit({ type: "turn.started" });

const match = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(input);
if (match) {
	emit({ type: "item.completed", item: { id: "rsn_1", type: "reasoning", text: "Storing code word." } });
	emit({ type: "item.started", item: { id: "cmd_1", type: "command_execution", command: "echo ok", status: "in_progress" } });
	emit({ type: "item.completed", item: { id: "cmd_1", type: "command_execution", command: "echo ok", exit_code: 0, aggregated_output: "ok", status: "completed" } });
	emit({ type: "item.completed", item: { id: "msg_1", type: "agent_message", text: "OK" } });
	emit({ type: "turn.completed", usage: { input_tokens: 14, cached_input_tokens: 4, output_tokens: 3 } });
	process.exit(0);
}

if (/history of bridges|3000-word/i.test(input)) {
	let n = 0;
	const iv = setInterval(() => {
		n += 1;
		emit({ type: "item.updated", item: { id: "msg_slow", type: "agent_message", text: "Bridges. ".repeat(n) } });
	}, 40);
	process.on("SIGTERM", () => {
		clearInterval(iv);
		process.exit(143);
	});
	setTimeout(() => {
		clearInterval(iv);
		emit({ type: "item.completed", item: { id: "msg_slow", type: "agent_message", text: "Done." } });
		emit({ type: "turn.completed", usage: { input_tokens: 20, output_tokens: 30 } });
		process.exit(0);
	}, 5000);
} else {
	let remembered = "";
	for (const h of history) {
		const m = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(h.input);
		if (m) remembered = m[1];
	}
	const reply = remembered || "none";
	emit({ type: "item.completed", item: { id: "msg_2", type: "agent_message", text: reply } });
	emit({ type: "turn.completed", usage: { input_tokens: 18, output_tokens: 5 } });
}
