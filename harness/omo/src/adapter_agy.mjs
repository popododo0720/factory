import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { createCliTurnRunner } from "../../lib/plugin.mjs";
import { classifyFailure, readCredentialFile, runAdapter } from "../../lib/protocol.mjs";

function hasAgyOAuth(cred) {
	return Boolean(
		(typeof cred?.access_token === "string" && cred.access_token) ||
			(typeof cred?.oauth_token === "string" && cred.oauth_token) ||
			(typeof cred?.token === "string" && cred.token),
	);
}

function isGeminiApiKeyOnly(cred) {
	return typeof cred?.api_key === "string" && cred.api_key.length > 0 && !hasAgyOAuth(cred);
}

export function buildAgyArgs(cmd, resumeId, cred) {
	const args = ["--output-format", "stream-json", "--dangerously-skip-permissions", "--no-server", "--model", cmd.model];
	if (isGeminiApiKeyOnly(cred)) args.push("--settings", JSON.stringify({ modelProvider: "gemini" }));
	if (resumeId) args.push("--conversation", resumeId);
	const prompt = cmd.instructions ? `${cmd.instructions}\n\n${cmd.input ?? ""}` : cmd.input ?? "";
	args.push("--print", prompt);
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

export const runAgyTurn = createCliTurnRunner({
	namespace: "agy",
	binEnv: "AGY_BIN",
	defaultBin: "agy",
	stdinMode: "ignore",
	buildArgs: (cmd, ctx, resumeId) => buildAgyArgs(cmd, resumeId, readCredentialFile(ctx.env)),
	prepareEnv: (baseEnv, sessionRoot) => ({ env: buildAgyEnv(baseEnv, sessionRoot) }),
	createState: ({ cmd, sessions, resumeId }) => ({
		sessionId: cmd.session_id,
		sessions,
		backendSessionId: resumeId || "",
		model: cmd.model,
		stepText: "",
		stepReasoning: "",
		lastText: "",
		toolMap: new Map(),
		errLines: [],
	}),
	handleEvent: handleAgyEvent,
});

export const runTurn = runAgyTurn;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/omo/adapter-agy")) {
	void runAdapter(runAgyTurn);
}
