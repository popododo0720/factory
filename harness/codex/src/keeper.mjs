import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { runKeeper } from "../../lib/keeper.mjs";

export function codexAuthPath(env = process.env) {
	if (env.CODEX_AUTH_PATH?.trim()) return env.CODEX_AUTH_PATH.trim();
	const base = env.FACTORY_LOGIN_DIR?.trim() || join(homedir(), ".codex");
	const direct = join(base, "auth.json");
	if (existsSync(direct)) return direct;
	return join(base, ".codex", "auth.json");
}

function jwtExpiry(token) {
	const parts = String(token).split(".");
	if (parts.length !== 3) return undefined;
	try {
		const payload = JSON.parse(Buffer.from(parts[1], "base64url").toString("utf8"));
		if (typeof payload?.exp === "number" && Number.isFinite(payload.exp)) {
			return new Date(payload.exp * 1000).toISOString();
		}
	} catch {}
	return undefined;
}

export function readCodexCredential(env = process.env) {
	const path = codexAuthPath(env);
	if (!existsSync(path)) {
		return { kind: "needs_login", why: `missing ${path}` };
	}
	let raw;
	try {
		raw = JSON.parse(readFileSync(path, "utf8"));
	} catch (err) {
		return { kind: "needs_login", why: `invalid auth JSON: ${err.message}` };
	}
	const apiKey = raw?.OPENAI_API_KEY;
	if (typeof apiKey === "string" && apiKey) {
		return {
			kind: "credential",
			credential: { api_key: apiKey },
			valid_until: raw.valid_until || new Date(Date.now() + 86_400_000).toISOString(),
		};
	}
	const access = raw?.tokens?.access_token || raw?.access_token;
	if (typeof access !== "string" || !access) {
		return { kind: "needs_login", why: "no access_token or OPENAI_API_KEY in Codex auth.json" };
	}
	const validUntil = raw?.valid_until || raw?.expires_at || jwtExpiry(access);
	if (!validUntil) {
		return { kind: "needs_login", why: "missing Codex token expiry" };
	}
	return {
		kind: "credential",
		credential: { access_token: access },
		valid_until: validUntil,
	};
}

export const readCredential = readCodexCredential;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/codex/keeper")) {
	void runKeeper({ readCred: readCodexCredential });
}
