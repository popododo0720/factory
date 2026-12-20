import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { runKeeper } from "../../lib/keeper.mjs";

export function omoAuthPath(env = process.env) {
	if (env.OMO_AUTH_PATH?.trim()) return env.OMO_AUTH_PATH.trim();
	const base = env.FACTORY_LOGIN_DIR?.trim() || join(homedir(), ".local", "share", "opencode");
	const direct = join(base, "auth.json");
	if (existsSync(direct)) return direct;
	return join(base, "opencode", "auth.json");
}

function stableDayExpiry(nowMs = Date.now()) {
	return new Date(Math.ceil(nowMs / 3_600_000) * 3_600_000 + 86_400_000).toISOString();
}

export function readOmoCredential(env = process.env) {
	const freeEnv = env.OMO_FREE_MODE?.trim() === "1";
	const path = omoAuthPath(env);
	if (!existsSync(path)) {
		if (freeEnv) {
			return { kind: "credential", credential: { mode: "free" }, valid_until: stableDayExpiry() };
		}
		return { kind: "needs_login", why: `missing ${path}` };
	}
	let raw;
	try {
		raw = JSON.parse(readFileSync(path, "utf8"));
	} catch (err) {
		return { kind: "needs_login", why: `invalid auth JSON: ${err.message}` };
	}
	const access = raw?.access_token || raw?.access || raw?.token;
	const apiKey = raw?.api_key || raw?.key;
	const hasAccess = typeof access === "string" && access;
	const hasApiKey = typeof apiKey === "string" && apiKey;
	if (!hasAccess && !hasApiKey) {
		if (raw?.mode === "free" || freeEnv) {
			return {
				kind: "credential",
				credential: { mode: "free" },
				valid_until: raw?.valid_until || raw?.expires_at || stableDayExpiry(),
			};
		}
		return { kind: "needs_login", why: "no access_token or api_key in omo auth.json" };
	}
	let validUntil = raw?.valid_until || raw?.expires_at;
	if (typeof raw?.expires === "number" && Number.isFinite(raw.expires)) {
		validUntil = new Date(raw.expires < 1e12 ? raw.expires * 1000 : raw.expires).toISOString();
	}
	if (!validUntil && hasApiKey) {
		validUntil = stableDayExpiry();
	}
	if (!validUntil) {
		return { kind: "needs_login", why: "missing omo token expiry" };
	}
	const cred = {};
	if (hasAccess) cred.access_token = access;
	if (hasApiKey) cred.api_key = apiKey;
	return { kind: "credential", credential: cred, valid_until: validUntil };
}

export const readCredential = readOmoCredential;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/omo/keeper")) {
	void runKeeper({ readCred: readOmoCredential });
}
