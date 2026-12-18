import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { ensureOpenAICompatModels, parseOpenAICompatEnv } from "../src/openai_compat.ts";

const tempDirs: string[] = [];
function makeTmp(): string {
	const d = mkdtempSync(join(tmpdir(), "openai-compat-"));
	tempDirs.push(d);
	return d;
}

after(() => {
	for (const d of tempDirs) rmSync(d, { recursive: true, force: true });
});

test("parseOpenAICompatEnv returns null when unset", () => {
	assert.equal(parseOpenAICompatEnv({}), null);
	assert.equal(parseOpenAICompatEnv({ PI_OPENAI_BASE_URL: "   " }), null);
});

test("parseOpenAICompatEnv parses defaults and CSV models", () => {
	const cfg = parseOpenAICompatEnv({
		PI_OPENAI_BASE_URL: "http://localhost:8000/v1",
		PI_OPENAI_MODELS: "qwen-a, qwen-b, qwen-a ",
	});
	assert.deepEqual(cfg, {
		provider: "openai-compat",
		baseUrl: "http://localhost:8000/v1",
		apiKey: "local-openai-compat",
		models: ["qwen-a", "qwen-b"],
		contextWindow: 131072,
		maxTokens: 8192,
	});
});

test("parseOpenAICompatEnv rejects invalid inputs", () => {
	assert.throws(() => parseOpenAICompatEnv({ PI_OPENAI_BASE_URL: "ftp://localhost/v1", PI_OPENAI_MODELS: "m" }), /http or https/);
	assert.throws(() => parseOpenAICompatEnv({ PI_OPENAI_BASE_URL: "not-a-url", PI_OPENAI_MODELS: "m" }), /valid URL/);
	assert.throws(() => parseOpenAICompatEnv({ PI_OPENAI_BASE_URL: "http://localhost:8000/v1" }), /at least one model/);
	assert.throws(() => parseOpenAICompatEnv({ PI_OPENAI_BASE_URL: "http://localhost:8000/v1", PI_OPENAI_MODEL: "m", PI_OPENAI_PROVIDER: "bad/name" }), /invalid characters/);
	assert.throws(() => parseOpenAICompatEnv({ PI_OPENAI_BASE_URL: "http://localhost:8000/v1", PI_OPENAI_MODEL: "m", PI_OPENAI_MAX_TOKENS: "0" }), /positive integer/);
});

test("ensureOpenAICompatModels merges with existing providers", () => {
	const dir = makeTmp();
	writeFileSync(
		join(dir, "models.json"),
		JSON.stringify({
			providers: {
				existing: { baseUrl: "http://127.0.0.1:9000/v1", api: "openai-completions", models: [{ id: "m0" }] },
			},
		}),
	);

	const wrote = ensureOpenAICompatModels(dir, {
		PI_OPENAI_BASE_URL: "http://localhost:8000/v1",
		PI_OPENAI_PROVIDER: "p150a",
		PI_OPENAI_MODEL: "qwen3-32b",
		PI_OPENAI_API_KEY: "tok",
		PI_OPENAI_CONTEXT_WINDOW: "65536",
		PI_OPENAI_MAX_TOKENS: "4096",
	});
	assert.equal(wrote, true);
	const out = JSON.parse(readFileSync(join(dir, "models.json"), "utf8"));
	assert.equal(out.providers.existing.baseUrl, "http://127.0.0.1:9000/v1");
	assert.deepEqual(out.providers.p150a, {
		baseUrl: "http://localhost:8000/v1",
		api: "openai-completions",
		apiKey: "tok",
		models: [{ id: "qwen3-32b", name: "qwen3-32b", contextWindow: 65536, maxTokens: 4096 }],
	});
});
