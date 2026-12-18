import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { classifyFailure, killGroup, readCredentialFile, runAdapter, SessionStore, spawnGroup } from "../../lib/protocol.mjs";

export function buildAgyArgs(cmd, resumeId) {
	const args = ["--print", "--output-format", "stream-json", "--dangerously-skip-permissions", "--no-server", "--model", cmd.model];
	if (resumeId) args.push("--conversation", resumeId);
	const prompt = cmd.instructions ? `${cmd.instructions}\n\n${cmd.input ?? ""}` : cmd.input ?? "";
	args.push(prompt);
	return args;
}

export function buildAgyEnv(baseEnv, sessionDir) {
	const agyHome = join(sessionDir, "agy-home");
	const cfgHome = join(sessionDir, "agy-config");
	mkdirSync(agyHome, { recursive: true });
	mkdirSync(cfgHome, { recursive: true });
	const env = { ...baseEnv, AGY_HOME: agyHome, XDG_CONFIG_HOME: cfgHome };
	const cred = readCredentialFile(baseEnv);
	if (cred) {
		const access = cred.access_token || cred.oauth_token || cred.token;
		if (typeof access === "string" && access) env.ANTIGRAVITY_ACCESS_TOKEN = access;
		if (typeof cred.api_key === "string" && cred.api_key) env.GEMINI_API_KEY = cred.api_key;
	}
	return env;
}

export function handleAgyEvent(ev, emitter, state) {
	if (!ev || typeof ev !== "object") return;
	const cid = ev.conversation_id || ev.session_id;
	if (typeof cid === "string" && cid && !state.backendSessionId) {
		state.backendSessionId = cid;
		state.sessions?.set(state.sessionId, cid);
	}

	if (ev.type === "step_start") {
		if (emitter.openStep !== 0) emitter.endStep({ text: state.stepText, reasoning: state.stepReasoning, model: state.model });
		emitter.startStep();
		state.stepText = "";
		state.stepReasoning = "";
		return;
	}
	if (ev.type === "delta" || ev.type === "text" || ev.type === "reasoning" || ev.type === "thinking") {
		const channel = ev.channel === "reasoning" || ev.type === "reasoning" || ev.type === "thinking" ? "reasoning" : "text";
		const txt = ev.text ?? ev.delta ?? "";
		if (typeof txt === "string" && txt) {
			if (channel === "reasoning") state.stepReasoning += txt;
			else {
				state.stepText += txt;
				state.lastText += txt;
			}
			emitter.delta(channel, txt);
		}
		return;
	}
	if (ev.type === "tool_call" || ev.type === "tool_start") {
		const key = ev.call_id || ev.id || `tool_${state.toolMap.size + 1}`;
		if (!state.toolMap.has(key)) {
			state.toolMap.set(key, emitter.toolStart(ev.name || ev.tool, ev.args ?? ev.input));
		}
		return;
	}
	if (ev.type === "tool_result" || ev.type === "tool_end") {
		const key = ev.call_id || ev.id || "";
		const callId = state.toolMap.get(key);
		if (callId) {
			state.toolMap.delete(key);
			emitter.toolEnd(callId, ev.result ?? ev.output, Boolean(ev.is_error || ev.error));
		}
		return;
	}
	if (ev.type === "result" || ev.type === "turn_end") {
		if (ev.is_error || (ev.outcome && ev.outcome !== "completed")) {
			if (emitter.openStep !== 0) emitter.endStep({ text: state.stepText, reasoning: state.stepReasoning, usage: ev.usage, model: state.model });
			const info = classifyFailure(String(ev.error || ev.result || state.errLines.join("\n")), 1);
			emitter.endTurn(info.outcome, info);
			return;
		}
		const finalText = typeof ev.result === "string" && ev.result ? ev.result : typeof ev.final_text === "string" && ev.final_text ? ev.final_text : state.lastText;
		if (emitter.openStep === 0) emitter.startStep();
		emitter.endStep({ text: state.stepText || finalText, reasoning: state.stepReasoning, usage: ev.usage, model: state.model });
		emitter.endTurn("completed", { final_text: finalText });
		return;
	}
	if (ev.type === "error") {
		state.errLines.push(String(ev.message || ev.error || JSON.stringify(ev)));
	}
}

export async function runAgyTurn(cmd, emitter, ctx) {
	const bin = ctx.env.AGY_BIN || "antigravity";
	const sessions = new SessionStore(ctx.sessionRoot, "agy");
	const resumeId = sessions.get(cmd.session_id);
	const args = buildAgyArgs(cmd, resumeId);
	const env = buildAgyEnv(ctx.env, ctx.sessionRoot);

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
			handleAgyEvent(JSON.parse(t), emitter, state);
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
}

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/omo/adapter-agy")) {
	void runAdapter(runAgyTurn);
}
