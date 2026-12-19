import { existsSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createCliTurnRunner } from "../../lib/plugin.mjs";
import { classifyFailure, readCredentialFile, runAdapter } from "../../lib/protocol.mjs";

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
			"-c",
			"cli_auth_credentials_store=file",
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
		"-c",
		"cli_auth_credentials_store=file",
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
			const tokens = { access_token: access, refresh_token: "" };
			if (typeof cred.id_token === "string" && cred.id_token) tokens.id_token = cred.id_token;
			if (typeof cred.account_id === "string" && cred.account_id) tokens.account_id = cred.account_id;
			if (typeof cred.login_owner_id === "string" && cred.login_owner_id) tokens.login_owner_id = cred.login_owner_id;
			if (cred.oauth_provenance && typeof cred.oauth_provenance === "object" && !Array.isArray(cred.oauth_provenance)) {
				tokens.oauth_provenance = cred.oauth_provenance;
			}
			const authObj = { tokens };
			if (typeof cred.auth_mode === "string" && cred.auth_mode) authObj.auth_mode = cred.auth_mode;
			if (typeof cred.last_refresh === "string" && cred.last_refresh) authObj.last_refresh = cred.last_refresh;
			if (authObj.auth_mode === "chatgpt" && !env.OPENAI_API_KEY) authObj.OPENAI_API_KEY = null;
			const authPath = join(codexHome, "auth.json");
			writeFileSync(authPath, `${JSON.stringify(authObj)}\n`, { mode: 0o600 });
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
			const info = classifyFailureForEvent(state.errLines.join("\n"));
			emitter.endTurn(info.outcome, info);
		}
	}
}

function classifyFailureForEvent(text) {
	return classifyFailure(text, 1);
}

export const runCodexTurn = createCliTurnRunner({
	namespace: "codex",
	binEnv: "CODEX_BIN",
	defaultBin: "codex",
	stdinMode: "prompt",
	buildArgs: (cmd, ctx, resumeId) => buildCodexArgs(cmd, ctx.workspace, resumeId),
	prepareEnv: (baseEnv, sessionRoot) => {
		const { env, cleanupAuth } = prepareCodexAuth(baseEnv, sessionRoot);
		return { env, cleanup: cleanupAuth };
	},
	createState: ({ cmd, sessions }) => ({
		sessionId: cmd.session_id,
		sessions,
		model: cmd.model,
		stepText: "",
		stepReasoning: "",
		lastText: "",
		seenLen: new Map(),
		itemCalls: new Map(),
		errLines: [],
	}),
	handleEvent: handleCodexEvent,
});

export const runTurn = runCodexTurn;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/codex/adapter")) {
	void runAdapter(runCodexTurn);
}
