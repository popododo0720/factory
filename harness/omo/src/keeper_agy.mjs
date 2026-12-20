import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { runKeeper } from "../../lib/keeper.mjs";

function stableDayExpiry(nowMs = Date.now()) {
	return new Date(Math.ceil(nowMs / 3_600_000) * 3_600_000 + 86_400_000).toISOString();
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

export function agyAuthPath(env = process.env) {
	if (env.AGY_AUTH_PATH?.trim()) return env.AGY_AUTH_PATH.trim();
	const base = env.FACTORY_LOGIN_DIR?.trim() || join(homedir(), ".gemini", "antigravity-cli");
	const direct = join(base, "auth.json");
	if (existsSync(direct)) return direct;
	return join(base, "agy", "auth.json");
}

export function readAgyCredential(env = process.env) {
	const path = agyAuthPath(env);
	if (!existsSync(path)) {
		return { kind: "needs_login", why: `missing ${path}` };
	}
	let raw;
	try {
		raw = JSON.parse(readFileSync(path, "utf8"));
	} catch (err) {
		return { kind: "needs_login", why: `invalid auth JSON: ${err.message}` };
	}
	const access = raw?.access_token || raw?.token || raw?.tokens?.access_token;
	const oauth = raw?.oauth_token || raw?.tokens?.oauth_token;
	const apiKey = raw?.api_key || raw?.GEMINI_API_KEY || raw?.key;
	const cred = {};
	if (typeof access === "string" && access) cred.access_token = access;
	if (typeof oauth === "string" && oauth) cred.oauth_token = oauth;
	if (typeof apiKey === "string" && apiKey) cred.api_key = apiKey;
	if (Object.keys(cred).length === 0) {
		return { kind: "needs_login", why: "no api_key, access_token, or oauth_token in agy auth.json" };
	}
	let validUntil = raw?.valid_until || raw?.expires_at;
	if (!validUntil && typeof raw?.expires === "number" && Number.isFinite(raw.expires)) {
		validUntil = new Date(raw.expires < 1e12 ? raw.expires * 1000 : raw.expires).toISOString();
	}
	if (!validUntil && (cred.access_token || cred.oauth_token)) {
		validUntil = jwtExpiry(cred.access_token || cred.oauth_token);
	}
	if (!validUntil && cred.api_key) {
		validUntil = stableDayExpiry();
	}
	if (!validUntil) {
		return { kind: "needs_login", why: "missing agy token expiry" };
	}
	return { kind: "credential", credential: cred, valid_until: validUntil };
}

export const readCredential = readAgyCredential;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/omo/keeper-agy")) {
	void runKeeper({ readCred: readAgyCredential });
}
