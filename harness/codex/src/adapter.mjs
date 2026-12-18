import { existsSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { classifyFailure, killGroup, readCredentialFile, runAdapter, SessionStore, spawnGroup } from "../../lib/protocol.mjs";

export function buildCodexArgs(cmd, workspace, resumeId) {
	if (resumeId) {
		const args = [
			"exec",
			"resume",
			"--json",
			"--skip-git-repo-check",
			"--dangerously-bypass-approvals-and-sandbox",
			"--model",
			cmd.model,
		];
		if (cmd.instructions) args.push("-c", `developer_instructions=${JSON.stringify(cmd.instructions)}`);
		args.push(resumeId, "-");
		return args;
	}
	const args = [
		"exec",
		"--json",
		"--skip-git-repo-check",
		"--dangerously-bypass-approvals-and-sandbox",
		"--model",
		cmd.model,
		"-C",
		workspace,
	];
	if (cmd.instructions) args.push("-c", `developer_instructions=${JSON.stringify(cmd.instructions)}`);
	args.push("-");
	return args;
}

export function prepareCodexAuth(baseEnv, sessionDir) {
	const codexHome = join(sessionDir, "codex-home");
	mkdirSync(codexHome, { recursive: true });
	const env = { ...baseEnv, CODEX_HOME: codexHome };
	const cred = readCredentialFile(baseEnv);
	let cleanupAuth = () => {};

	if (cred) {
		if (typeof cred.api_key === "string" && cred.api_key) {
			env.OPENAI_API_KEY = cred.api_key;
		}
		const access = cred.access_token || cred.token;
		if (typeof access === "string" && access) {
			const authPath = join(codexHome, "auth.json");
			writeFileSync(authPath, `${JSON.stringify({ tokens: { access_token: access } })}\n`, { mode: 0o600 });
			cleanupAuth = () => {
				if (existsSync(authPath)) rmSync(authPath, { force: true });
			};
		}
	}
	return { env, cleanupAuth };
}

export function handleCodexEvent(ev, emitter, state) {
	if (!ev || typeof ev !== "object") return;
	if (ev.type === "thread.started" && typeof ev.thread_id === "string" && ev.thread_id) {
		state.sessions?.set(state.sessionId, ev.thread_id);
		return;
	}
	if (ev.type === "turn.started") {
		if (emitter.openStep === 0) {
			emitter.startStep();
			state.stepText = "";
			state.stepReasoning = "";
			state.seenLen = new Map();
		}
		return;
	}
	if (ev.type === "item.started" && ev.item) {
		const it = ev.item;
		if (it.type === "command_execution") {
			const callId = emitter.toolStart("bash", { command: it.command ?? "" });
			if (it.id) state.itemCalls.set(it.id, callId);
		} else if (it.type === "mcp_tool_call") {
			const callId = emitter.toolStart(it.tool || "mcp", it.arguments ?? {});
			if (it.id) state.itemCalls.set(it.id, callId);
		}
		return;
	}
	if (ev.type === "item.updated" && ev.item) {
		const it = ev.item;
		if (it.type === "agent_message" && typeof it.text === "string") {
			const prev = state.seenLen.get(it.id ?? "msg") ?? 0;
			if (it.text.length > prev) {
				const chunk = it.text.slice(prev);
				state.seenLen.set(it.id ?? "msg", it.text.length);
				state.stepText += chunk;
				state.lastText = it.text;
				emitter.delta("text", chunk);
			}
		} else if (it.type === "reasoning" && typeof it.text === "string") {
			const prev = state.seenLen.get(it.id ?? "rsn") ?? 0;
			if (it.text.length > prev) {
				const chunk = it.text.slice(prev);
				state.seenLen.set(it.id ?? "rsn", it.text.length);
				state.stepReasoning += chunk;
				emitter.delta("reasoning", chunk);
			}
		}
		return;
	}
	if (ev.type === "item.completed" && ev.item) {
		const it = ev.item;
		if (it.type === "agent_message" && typeof it.text === "string") {
			const prev = state.seenLen.get(it.id ?? "msg") ?? 0;
			if (it.text.length > prev) {
				const chunk = it.text.slice(prev);
				state.seenLen.set(it.id ?? "msg", it.text.length);
				state.stepText += chunk;
				emitter.delta("text", chunk);
			}
			state.lastText = it.text;
		} else if (it.type === "reasoning" && typeof it.text === "string") {
			const prev = state.seenLen.get(it.id ?? "rsn") ?? 0;
			if (it.text.length > prev) {
				const chunk = it.text.slice(prev);
				state.seenLen.set(it.id ?? "rsn", it.text.length);
				state.stepReasoning += chunk;
				emitter.delta("reasoning", chunk);
			}
		} else if (it.type === "command_execution" || it.type === "mcp_tool_call") {
			let callId = it.id ? state.itemCalls.get(it.id) : undefined;
			if (!callId) {
				callId = emitter.toolStart(it.type === "command_execution" ? "bash" : it.tool || "mcp", it.command ?? it.arguments ?? {});
			} else {
				state.itemCalls.delete(it.id);
			}
			const isErr = it.status === "failed" || (typeof it.exit_code === "number" && it.exit_code !== 0) || Boolean(it.error);
			const result = it.aggregated_output ?? it.result ?? it.error ?? (it.exit_code !== undefined ? { exit_code: it.exit_code } : "ok");
			emitter.toolEnd(callId, result, isErr);
		}
		return;
	}
	if (ev.type === "turn.completed") {
		if (emitter.openStep === 0) emitter.startStep();
		emitter.endStep({ text: state.stepText || state.lastText, reasoning: state.stepReasoning, usage: ev.usage, model: state.model });
		emitter.endTurn("completed", { final_text: state.lastText });
		return;
	}
	if (ev.type === "turn.failed" || ev.type === "error") {
		const msg = ev.error?.message ?? ev.message ?? JSON.stringify(ev);
		if (msg) state.errLines.push(msg);
		if (ev.type === "turn.failed") {
			if (emitter.openStep !== 0) emitter.endStep({ text: state.stepText, reasoning: state.stepReasoning, model: state.model });
			const info = classifyFailure(state.errLines.join("\n"), 1);
			emitter.endTurn(info.outcome, info);
		}
	}
}

export async function runCodexTurn(cmd, emitter, ctx) {
	const bin = ctx.env.CODEX_BIN || "codex";
	const sessions = new SessionStore(ctx.sessionRoot, "codex");
	const resumeId = sessions.get(cmd.session_id);
	const args = buildCodexArgs(cmd, ctx.workspace, resumeId);
	const { env, cleanupAuth } = prepareCodexAuth(ctx.env, ctx.sessionRoot);

	emitter.context({
		model: cmd.model,
		system_prompt: cmd.instructions || "",
	});

	const state = {
		sessionId: cmd.session_id,
		sessions,
		model: cmd.model,
		stepText: "",
		stepReasoning: "",
		lastText: "",
		seenLen: new Map(),
		itemCalls: new Map(),
		errLines: [],
	};

	try {
		const child = spawnGroup(bin, args, { cwd: ctx.workspace, env, stdin: "pipe" });
		const onAbort = () => {
			void killGroup(child, 1500);
		};
		if (ctx.signal.aborted) {
			await killGroup(child, 500);
			emitter.endTurn("aborted");
			return;
		}
		ctx.signal.addEventListener("abort", onAbort, { once: true });

		child.stdin.write(cmd.input ?? "");
		child.stdin.end();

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
				handleCodexEvent(JSON.parse(t), emitter, state);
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
				emitter.endStep({ text: state.stepText || state.lastText, reasoning: state.stepReasoning, model: cmd.model });
				emitter.endTurn("completed", { final_text: state.lastText });
			} else {
				const detail = [...state.errLines, ...stderrLines].join("\n");
				const info = classifyFailure(detail, exitCode);
				emitter.endTurn(info.outcome, info);
			}
		}
	} finally {
		cleanupAuth();
	}
}

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/codex/adapter")) {
	void runAdapter(runCodexTurn);
}
