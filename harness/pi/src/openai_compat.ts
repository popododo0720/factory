import { existsSync, mkdirSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import { join } from "node:path";

export type OpenAICompatConfig = {
	provider: string;
	baseUrl: string;
	apiKey: string;
	models: string[];
	contextWindow: number;
	maxTokens: number;
};

const PROVIDER_RE = /^[A-Za-z0-9._-]+$/;

function parsePositiveInt(raw: string | undefined, name: string, fallback: number): number {
	const v = raw?.trim();
	if (!v) return fallback;
	if (!/^[1-9][0-9]*$/.test(v)) {
		throw new Error(`${name} must be a positive integer`);
	}
	const n = Number(v);
	if (!Number.isSafeInteger(n) || n <= 0) {
		throw new Error(`${name} must be a positive integer`);
	}
	return n;
}

export function parseOpenAICompatEnv(env: NodeJS.ProcessEnv): OpenAICompatConfig | null {
	const baseRaw = env.PI_OPENAI_BASE_URL?.trim();
	if (!baseRaw) return null;

	let parsed: URL;
	try {
		parsed = new URL(baseRaw);
	} catch {
		throw new Error(`PI_OPENAI_BASE_URL is not a valid URL: ${baseRaw}`);
	}
	if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
		throw new Error(`PI_OPENAI_BASE_URL must use http or https: ${baseRaw}`);
	}

	const provider = env.PI_OPENAI_PROVIDER?.trim() || "openai-compat";
	if (!PROVIDER_RE.test(provider)) {
		throw new Error(`PI_OPENAI_PROVIDER contains invalid characters: ${provider}`);
	}

	const rawList = env.PI_OPENAI_MODELS?.trim() || env.PI_OPENAI_MODEL?.trim() || "";
	const seen = new Set<string>();
	const models: string[] = [];
	for (const part of rawList.split(",")) {
		const id = part.trim();
		if (!id || seen.has(id)) continue;
		seen.add(id);
		models.push(id);
	}
	if (models.length === 0) {
		throw new Error("PI_OPENAI_MODELS or PI_OPENAI_MODEL must list at least one model id");
	}

	const apiKey = env.PI_OPENAI_API_KEY?.trim() || "local-openai-compat";
	const contextWindow = parsePositiveInt(env.PI_OPENAI_CONTEXT_WINDOW, "PI_OPENAI_CONTEXT_WINDOW", 131072);
	const maxTokens = parsePositiveInt(env.PI_OPENAI_MAX_TOKENS, "PI_OPENAI_MAX_TOKENS", 8192);

	return { provider, baseUrl: baseRaw, apiKey, models, contextWindow, maxTokens };
}

export function ensureOpenAICompatModels(agentDir: string, env: NodeJS.ProcessEnv): boolean {
	const cfg = parseOpenAICompatEnv(env);
	if (!cfg) return false;

	mkdirSync(agentDir, { recursive: true });
	const target = join(agentDir, "models.json");
	let root: { providers?: Record<string, unknown>; [k: string]: unknown } = {};
	if (existsSync(target)) {
		const parsed = JSON.parse(readFileSync(target, "utf8"));
		if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
			root = parsed as typeof root;
		}
	}
	const providers =
		root.providers && typeof root.providers === "object" && !Array.isArray(root.providers)
			? { ...root.providers }
			: {};

	providers[cfg.provider] = {
		baseUrl: cfg.baseUrl,
		api: "openai-completions",
		apiKey: cfg.apiKey,
		models: cfg.models.map((id) => ({
			id,
			name: id,
			contextWindow: cfg.contextWindow,
			maxTokens: cfg.maxTokens,
		})),
	};

	const next = { ...root, providers };
	const tmp = join(agentDir, `models.json.${process.pid}.${Date.now()}.tmp`);
	writeFileSync(tmp, `${JSON.stringify(next, null, 2)}\n`, { mode: 0o600 });
	renameSync(tmp, target);
	return true;
}
