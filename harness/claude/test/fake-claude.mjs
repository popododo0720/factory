#!/usr/bin/env node
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const args = process.argv.slice(2);
let model = "";
let resumeId = "";
let instructions = "";
for (let i = 0; i < args.length; i += 1) {
	if (args[i] === "--model") model = args[++i] ?? "";
	else if (args[i] === "--resume") resumeId = args[++i] ?? "";
	else if (args[i] === "--append-system-prompt") instructions = args[++i] ?? "";
}
const input = args[args.length - 1] ?? "";

if (input.includes("SCENARIO:429") || process.env.FAKE_CLAUDE_SCENARIO === "429") {
	console.error("Error: 429 rate_limit_exceeded retry-after: 15s");
	process.exit(1);
}
if (input.includes("SCENARIO:401") || process.env.FAKE_CLAUDE_SCENARIO === "401" || process.env.CLAUDE_CODE_OAUTH_TOKEN === "reject-me") {
	console.error("Error: 401 authentication_error token expired");
	process.exit(1);
}

const cfgDir = process.env.CLAUDE_CONFIG_DIR || process.cwd();
mkdirSync(cfgDir, { recursive: true });
const sid = resumeId || `cl_${createHash("sha256").update(`${Date.now()}:${Math.random()}`).digest("hex").slice(0, 12)}`;
const sessFile = join(cfgDir, `${sid}.json`);
const history = existsSync(sessFile) ? JSON.parse(readFileSync(sessFile, "utf8")) : [];
history.push({ input, model, instructions });
writeFileSync(sessFile, JSON.stringify(history));

const emit = (o) => process.stdout.write(`${JSON.stringify(o)}\n`);

emit({ type: "system", subtype: "init", session_id: sid, model });

const match = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(input);
if (match) {
	emit({ type: "stream_event", event: { type: "message_start" } });
	emit({ type: "stream_event", event: { type: "content_block_delta", delta: { type: "thinking_delta", thinking: "Recording word." } } });
	emit({ type: "assistant", message: { content: [{ type: "tool_use", id: "toolu_1", name: "Bash", input: { command: "echo ok", meta: { blob_file: "x.png", media_type: "image/png" } } }] } });
	emit({ type: "user", message: { content: [{ type: "tool_result", tool_use_id: "toolu_1", content: "ok", is_error: false }] } });
	emit({ type: "stream_event", event: { type: "message_start" } });
	emit({ type: "stream_event", event: { type: "content_block_delta", delta: { type: "text_delta", text: "OK" } } });
	emit({ type: "result", subtype: "success", is_error: false, result: "OK", session_id: sid, total_cost_usd: 0.001, usage: { input_tokens: 12, output_tokens: 4, cache_read_input_tokens: 2 } });
	process.exit(0);
}

if (/history of bridges|3000-word/i.test(input)) {
	emit({ type: "stream_event", event: { type: "message_start" } });
	const child = setInterval(() => {
		emit({ type: "stream_event", event: { type: "content_block_delta", delta: { type: "text_delta", text: "Bridge chunk. " } } });
	}, 40);
	process.on("SIGTERM", () => {
		clearInterval(child);
		process.exit(143);
	});
	setTimeout(() => {
		clearInterval(child);
		emit({ type: "result", subtype: "success", is_error: false, result: "Bridge essay complete.", session_id: sid, usage: { input_tokens: 20, output_tokens: 50 } });
		process.exit(0);
	}, 5000);
} else {
	let remembered = "";
	for (const h of history) {
		const m = /Remember this code word:\s*([A-Za-z0-9]+)/i.exec(h.input);
		if (m) remembered = m[1];
	}
	const reply = remembered || "none";
	emit({ type: "stream_event", event: { type: "message_start" } });
	emit({ type: "stream_event", event: { type: "content_block_delta", delta: { type: "text_delta", text: reply } } });
	emit({ type: "result", subtype: "success", is_error: false, result: reply, session_id: sid, total_cost_usd: 0.002, usage: { input_tokens: 15, output_tokens: 6 } });
}
