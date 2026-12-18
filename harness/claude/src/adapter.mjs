import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { classifyFailure, killGroup, readCredentialFile, runAdapter, SessionStore, spawnGroup } from "../../lib/protocol.mjs";

export function buildClaudeArgs(cmd, resumeId) {
	const args = [
		"-p",
		"--output-format",
		"stream-json",
		"--verbose",
		"--include-partial-messages",
		"--dangerously-skip-permissions",
		"--model",
		cmd.model,
	];
	if (cmd.instructions) {
		args.push("--append-system-prompt", cmd.instructions);
	}
	if (resumeId) {
		args.push("--resume", resumeId);
	}
	args.push(cmd.input ?? "");
	return args;
}

export function buildClaudeEnv(baseEnv, sessionDir) {
	const env = { ...baseEnv };
	const configDir = join(sessionDir, "claude-config");
	mkdirSync(configDir, { recursive: true });
	env.CLAUDE_CONFIG_DIR = configDir;
	const cred = readCredentialFile(baseEnv);
	if (cred) {
		const oauth = cred.access_token || cred.oauth_token || cred.token;
		if (typeof oauth === "string" && oauth) env.CLAUDE_CODE_OAUTH_TOKEN = oauth;
		if (typeof cred.api_key === "string" && cred.api_key) env.ANTHROPIC_API_KEY = cred.api_key;
	}
	return env;
}

export function handleClaudeEvent(ev, emitter, state) {
	if (!ev || typeof ev !== "object") return;
	if (typeof ev.session_id === "string" && ev.session_id && !state.backendSessionId) {
		state.backendSessionId = ev.session_id;
		state.sessions?.set(state.sessionId, ev.session_id);
	}

	if (ev.type === "stream_event") {
		const se = ev.event;
		if (!se) return;
		if (se.type === "message_start" || se.type === "content_block_start" || se.type === "content_block_delta") {
			if (emitter.openStep === 0) {
				emitter.startStep();
				state.stepText = "";
				state.stepReasoning = "";
				state.streamedInStep = false;
			}
		}
		if (se.type === "content_block_delta") {
			const d = se.delta;
			if (d?.type === "text_delta" && typeof d.text === "string" && d.text) {
				state.streamedInStep = true;
				state.stepText += d.text;
				state.lastText += d.text;
				emitter.delta("text", d.text);
			} else if (d?.type === "thinking_delta" && typeof d.thinking === "string" && d.thinking) {
				state.streamedInStep = true;
				state.stepReasoning += d.thinking;
				emitter.delta("reasoning", d.thinking);
			}
		}
		return;
	}

	if (ev.type === "assistant") {
		if (state.sawToolResultInStep && emitter.openStep !== 0) {
			emitter.endStep({ text: state.stepText, reasoning: state.stepReasoning, model: state.model });
			state.stepText = "";
			state.stepReasoning = "";
			state.streamedInStep = false;
			state.sawToolResultInStep = false;
		}
		if (emitter.openStep === 0) {
			emitter.startStep();
			state.stepText = "";
			state.stepReasoning = "";
			state.streamedInStep = false;
		}
		const content = Array.isArray(ev.message?.content) ? ev.message.content : [];
		for (const block of content) {
			if (block?.type === "thinking" && typeof block.thinking === "string" && block.thinking && !state.streamedInStep) {
				state.stepReasoning += block.thinking;
				emitter.delta("reasoning", block.thinking);
			} else if (block?.type === "text" && typeof block.text === "string" && block.text && !state.streamedInStep) {
				state.stepText += block.text;
				state.lastText = block.text;
				emitter.delta("text", block.text);
			} else if (block?.type === "tool_use") {
				const key = block.id || `tool_${state.toolMap.size + 1}`;
				if (!state.toolMap.has(key)) {
					const callId = emitter.toolStart(block.name, block.input);
					state.toolMap.set(key, callId);
				}
			}
		}
		if (ev.message?.usage) state.lastUsage = ev.message.usage;
		return;
	}

	if (ev.type === "user") {
		const content = Array.isArray(ev.message?.content) ? ev.message.content : [];
		for (const block of content) {
			if (block?.type === "tool_result") {
				const key = block.tool_use_id || "";
				const callId = state.toolMap.get(key);
				if (callId) {
					state.toolMap.delete(key);
					emitter.toolEnd(callId, block.content, Boolean(block.is_error));
					state.sawToolResultInStep = true;
				}
			}
		}
		return;
	}

	if (ev.type === "result") {
		const usage = ev.usage
			? {
					...ev.usage,
					total_cost_usd: ev.total_cost_usd ?? ev.usage.total_cost_usd,
				}
			: state.lastUsage;
		if (ev.is_error) {
			if (emitter.openStep !== 0) {
				emitter.endStep({ text: state.stepText, reasoning: state.stepReasoning, usage, model: state.model });
			}
			const info = classifyFailure(typeof ev.result === "string" ? ev.result : state.errLines.join("\n"), 1);
			emitter.endTurn(info.outcome, info);
			return;
		}
		const finalText = typeof ev.result === "string" && ev.result ? ev.result : state.lastText;
		if (emitter.openStep === 0) emitter.startStep();
		emitter.endStep({ text: state.stepText || finalText, reasoning: state.stepReasoning, usage, model: state.model });
		emitter.endTurn("completed", { final_text: finalText });
	}
}

export async function runClaudeTurn(cmd, emitter, ctx) {
	const bin = ctx.env.CLAUDE_BIN || "claude";
	const sessions = new SessionStore(ctx.sessionRoot, "claude");
	const resumeId = sessions.get(cmd.session_id);
	const args = buildClaudeArgs(cmd, resumeId);
	const env = buildClaudeEnv(ctx.env, ctx.sessionRoot);

	emitter.context({
		model: cmd.model,
		system_prompt: cmd.instructions || "",
	});

	const state = {
		sessionId: cmd.session_id,
		sessions,
		backendSessionId: resumeId || "",
		model: cmd.model,
		stepText: "",
		stepReasoning: "",
		lastText: "",
		lastUsage: undefined,
		streamedInStep: false,
		sawToolResultInStep: false,
		toolMap: new Map(),
		errLines: [],
	};

	const child = spawnGroup(bin, args, { cwd: ctx.workspace, env, stdin: "ignore" });
	const onAbort = () => {
		void killGroup(child, 1500);
	};
	if (ctx.signal.aborted) {
		await killGroup(child, 500);
		emitter.endTurn("aborted");
		return;
	}
	ctx.signal.addEventListener("abort", onAbort, { once: true });

	const stderrLines = [];
	const errRl = createInterface({ input: child.stderr });
	errRl.on("line", (line) => {
		if (line) stderrLines.push(line);
	});

	const outRl = createInterface({ input: child.stdout });
	outRl.on("line", (line) => {
		const t = line.trim();
		if (!t) return;
		try {
			const ev = JSON.parse(t);
			handleClaudeEvent(ev, emitter, state);
		} catch {
			state.errLines.push(t);
		}
	});

	const exitCode = await new Promise((resolve) => {
		child.on("close", (code, sig) => resolve(code ?? (sig ? 130 : 1)));
		child.on("error", (err) => {
			state.errLines.push(err.message);
			resolve(127);
		});
	});
	ctx.signal.removeEventListener("abort", onAbort);
	outRl.close();
	errRl.close();

	if (ctx.signal.aborted) {
		emitter.endTurn("aborted");
		return;
	}
	if (!emitter.ended) {
		if (exitCode === 0) {
			if (emitter.openStep === 0) emitter.startStep();
			emitter.endStep({ text: state.stepText || state.lastText, reasoning: state.stepReasoning, usage: state.lastUsage, model: cmd.model });
			emitter.endTurn("completed", { final_text: state.lastText });
		} else {
			const detail = [...state.errLines, ...stderrLines].join("\n");
			const info = classifyFailure(detail, exitCode);
			emitter.endTurn(info.outcome, info);
		}
	}
}

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/claude/adapter")) {
	void runAdapter(runClaudeTurn);
}
