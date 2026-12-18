import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { classifyFailure, killGroup, readCredentialFile, runAdapter, SessionStore, spawnGroup } from "../../lib/protocol.mjs";

export function buildOpenCodeArgs(cmd, resumeId) {
	const args = ["run", "--format", "json", "--auto", "--thinking", "--model", cmd.model];
	if (resumeId) args.push("--session", resumeId);
	const prompt = cmd.instructions ? `${cmd.instructions}\n\n${cmd.input ?? ""}` : cmd.input ?? "";
	args.push(prompt);
	return args;
}

export function buildOpenCodeEnv(baseEnv, sessionDir) {
	const dataHome = join(sessionDir, "opencode-data");
	const configHome = join(sessionDir, "opencode-config");
	mkdirSync(dataHome, { recursive: true });
	mkdirSync(configHome, { recursive: true });
	const env = { ...baseEnv, XDG_DATA_HOME: dataHome, XDG_CONFIG_HOME: configHome };
	const cred = readCredentialFile(baseEnv);
	if (cred) {
		if (typeof cred.api_key === "string" && cred.api_key) {
			env.OPENCODE_API_KEY = cred.api_key;
			env.OPENAI_API_KEY = env.OPENAI_API_KEY || cred.api_key;
		}
		const tok = cred.access_token || cred.token;
		if (typeof tok === "string" && tok) {
			env.OPENCODE_TOKEN = tok;
		}
	}
	return env;
}

export function handleOpenCodeEvent(ev, emitter, state) {
	if (!ev || typeof ev !== "object") return;
	const sid = ev.sessionID || ev.session_id || ev.part?.sessionID;
	if (typeof sid === "string" && sid && !state.backendSessionId) {
		state.backendSessionId = sid;
		state.sessions?.set(state.sessionId, sid);
	}

	if (ev.type === "step_start") {
		if (emitter.openStep !== 0) {
			emitter.endStep({ text: state.stepText, reasoning: state.stepReasoning, model: state.model });
		}
		emitter.startStep();
		state.stepText = "";
		state.stepReasoning = "";
		return;
	}

	if (ev.type === "reasoning") {
		const txt = ev.part?.text ?? ev.text ?? "";
		if (typeof txt === "string" && txt) {
			state.stepReasoning += txt;
			emitter.delta("reasoning", txt);
		}
		return;
	}

	if (ev.type === "text") {
		const txt = ev.part?.text ?? ev.text ?? "";
		if (typeof txt === "string" && txt) {
			state.stepText += txt;
			state.lastText += txt;
			emitter.delta("text", txt);
		}
		return;
	}

	if (ev.type === "tool_use") {
		const part = ev.part ?? ev;
		const key = part.callID || part.id || `tool_${state.toolMap.size + 1}`;
		const toolName = part.tool || part.name || "tool";
		const st = part.state ?? {};
		if (st.status === "completed" || st.status === "error" || part.output !== undefined) {
			let callId = state.toolMap.get(key);
			if (!callId) callId = emitter.toolStart(toolName, st.input ?? part.input);
			else state.toolMap.delete(key);
			const out = st.status === "error" ? st.error ?? st.output ?? "tool error" : st.output ?? part.output ?? "ok";
			emitter.toolEnd(callId, out, st.status === "error");
		} else if (!state.toolMap.has(key)) {
			state.toolMap.set(key, emitter.toolStart(toolName, st.input ?? part.input));
		}
		return;
	}

	if (ev.type === "step_finish") {
		const part = ev.part ?? ev;
		const tokens = part.tokens;
		const usage = tokens
			? {
					input: tokens.input ?? 0,
					output: tokens.output ?? 0,
					cache_read: tokens.cache?.read,
					cache_write: tokens.cache?.write,
					cost_usd: part.cost ?? ev.cost,
				}
			: undefined;
		emitter.endStep({ text: state.stepText, reasoning: state.stepReasoning, usage, model: state.model });
		state.stepText = "";
		state.stepReasoning = "";
		return;
	}

	if (ev.type === "error") {
		const msg = ev.error?.data?.message || ev.error?.message || ev.message || JSON.stringify(ev);
		state.errLines.push(String(msg));
	}
}

export async function runOpenCodeTurn(cmd, emitter, ctx) {
	const bin = ctx.env.OPENCODE_BIN || "opencode";
	const sessions = new SessionStore(ctx.sessionRoot, "opencode");
	const resumeId = sessions.get(cmd.session_id);
	const args = buildOpenCodeArgs(cmd, resumeId);
	const env = buildOpenCodeEnv(ctx.env, ctx.sessionRoot);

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
			handleOpenCodeEvent(JSON.parse(t), emitter, state);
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
		if (exitCode === 0 && state.errLines.length === 0) {
			if (emitter.openStep === 0 && emitter.stepCount === 0) emitter.startStep();
			if (emitter.openStep !== 0) {
				emitter.endStep({ text: state.stepText || state.lastText, reasoning: state.stepReasoning, model: cmd.model });
			}
			emitter.endTurn("completed", { final_text: state.lastText });
		} else {
			const detail = [...state.errLines, ...stderrLines].join("\n");
			const info = classifyFailure(detail, exitCode || 1);
			emitter.endTurn(info.outcome, info);
		}
	}
}

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/omo/adapter")) {
	void runAdapter(runOpenCodeTurn);
}
