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
	const credential = { access_token: access };
	const idToken = raw?.tokens?.id_token || raw?.id_token;
	if (typeof idToken === "string" && idToken) credential.id_token = idToken;
	const accountId = raw?.tokens?.account_id || raw?.account_id;
	if (typeof accountId === "string" && accountId) credential.account_id = accountId;
	const loginOwnerId = raw?.tokens?.login_owner_id || raw?.login_owner_id;
	if (typeof loginOwnerId === "string" && loginOwnerId) credential.login_owner_id = loginOwnerId;
	const oauthProv = raw?.tokens?.oauth_provenance || raw?.oauth_provenance;
	if (oauthProv && typeof oauthProv === "object" && !Array.isArray(oauthProv)) {
		credential.oauth_provenance = oauthProv;
	}
	if (typeof raw?.auth_mode === "string" && raw.auth_mode) credential.auth_mode = raw.auth_mode;
	if (typeof raw?.last_refresh === "string" && raw.last_refresh) credential.last_refresh = raw.last_refresh;
	return {
		kind: "credential",
		credential,
		valid_until: validUntil,
	};
}

export const readCredential = readCodexCredential;

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("/codex/keeper")) {
	void runKeeper({ readCred: readCodexCredential });
}
