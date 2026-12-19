import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { runKeeper } from "../../lib/keeper.mjs";

export function piAuthPath(env = process.env) {
	if (env.PI_AUTH_PATH?.trim()) return env.PI_AUTH_PATH.trim();
	const base = env.FACTORY_LOGIN_DIR?.trim() || join(homedir(), ".pi", "agent");
	const direct = join(base, "auth.json");
	if (existsSync(direct)) return direct;
	return join(base, "agent", "auth.json");
}

export function readPiCredential(env = process.env) {
	const path = piAuthPath(env);
	if (!existsSync(path)) {
		return { kind: "needs_login", why: `missing ${path}` };
	}
	let raw;
	try {
		raw = JSON.parse(readFileSync(path, "utf8"));
	} catch (err) {
		return { kind: "needs_login", why: `invalid auth JSON: ${err.message}` };
	}
	const access = raw?.access_token || raw?.token;
	const apiKey = raw?.api_key || raw?.key;
	if ((typeof access !== "string" || !access) && (typeof apiKey !== "string" || !apiKey)) {
		return { kind: "needs_login", why: "no access_token or api_key in pi auth.json" };
	}
	let validUntil = raw?.valid_until || raw?.expires_at;
	if (typeof raw?.expires === "number" && Number.isFinite(raw.expires)) {
		validUntil = new Date(raw.expires < 1e12 ? raw.expires * 1000 : raw.expires).toISOString();
	}
	if (!validUntil && typeof apiKey === "string" && apiKey) {
		validUntil = new Date(Date.now() + 86_400_000).toISOString();
	}
	if (!validUntil) {
		return { kind: "needs_login", why: "missing pi token expiry" };
	}
	const credential = {};
	if (typeof access === "string" && access) credential.access_token = access;
	if (typeof apiKey === "string" && apiKey) credential.api_key = apiKey;
	return { kind: "credential", credential, valid_until: validUntil };
}

export const readCredential = readPiCredential;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/pi/keeper")) {
	void runKeeper({ readCred: readPiCredential });
}
