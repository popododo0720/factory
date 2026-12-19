import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { runKeeper } from "../../lib/keeper.mjs";

export function claudeCredPath(env = process.env) {
	if (env.CLAUDE_CRED_PATH?.trim()) return env.CLAUDE_CRED_PATH.trim();
	const base = env.FACTORY_LOGIN_DIR?.trim() || join(homedir(), ".claude");
	const direct = join(base, ".credentials.json");
	if (existsSync(direct)) return direct;
	return join(base, ".claude", ".credentials.json");
}

export function readClaudeCredential(env = process.env) {
	const path = claudeCredPath(env);
	if (!existsSync(path)) {
		return { kind: "needs_login", why: `missing ${path}` };
	}
	let raw;
	try {
		raw = JSON.parse(readFileSync(path, "utf8"));
	} catch (err) {
		return { kind: "needs_login", why: `invalid credentials JSON: ${err.message}` };
	}
	const oauth = raw?.claudeAiOauth;
	const token = oauth?.accessToken || raw?.access_token;
	if (typeof token !== "string" || !token) {
		return { kind: "needs_login", why: "no accessToken in Claude credentials" };
	}
	const expiresAt = oauth?.expiresAt;
	let validUntil = raw?.valid_until;
	if (typeof expiresAt === "number" && Number.isFinite(expiresAt)) {
		validUntil = new Date(expiresAt < 1e12 ? expiresAt * 1000 : expiresAt).toISOString();
	}
	if (!validUntil) {
		return { kind: "needs_login", why: "missing Claude token expiry" };
	}
	return {
		kind: "credential",
		credential: { access_token: token },
		valid_until: validUntil,
	};
}

export const readCredential = readClaudeCredential;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/claude/keeper")) {
	void runKeeper({ readCred: readClaudeCredential });
}
