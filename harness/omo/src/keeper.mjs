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

export function readOmoCredential(env = process.env) {
	const path = omoAuthPath(env);
	if (!existsSync(path)) {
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
	if (!access && !apiKey) {
		return { kind: "needs_login", why: "no access_token or api_key in omo auth.json" };
	}
	let validUntil = raw?.valid_until || raw?.expires_at;
	if (typeof raw?.expires === "number" && Number.isFinite(raw.expires)) {
		validUntil = new Date(raw.expires < 1e12 ? raw.expires * 1000 : raw.expires).toISOString();
	}
	if (!validUntil && apiKey) {
		validUntil = new Date(Date.now() + 86_400_000).toISOString();
	}
	if (!validUntil) {
		return { kind: "needs_login", why: "missing omo token expiry" };
	}
	const cred = {};
	if (typeof access === "string" && access) cred.access_token = access;
	if (typeof apiKey === "string" && apiKey) cred.api_key = apiKey;
	return { kind: "credential", credential: cred, valid_until: validUntil };
}

export const readCredential = readOmoCredential;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/omo/keeper")) {
	void runKeeper({ readCred: readOmoCredential });
}
