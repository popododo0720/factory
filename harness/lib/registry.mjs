import { existsSync, readdirSync, readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { parsePluginManifest, validateKeeperModule, validatePluginModule } from "./plugin.mjs";

const SKIP_DIRS = new Set(["lib", "node_modules"]);
const MANIFEST_RE = /^plugin(?:\.[a-z0-9._-]+)?\.json$/;

export function defaultHarnessRoot() {
	return dirname(dirname(fileURLToPath(import.meta.url)));
}

function listDirManifests(dir) {
	const files = [];
	for (const ent of readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
		if (ent.isFile() && MANIFEST_RE.test(ent.name)) {
			files.push(join(dir, ent.name));
		}
	}
	return files;
}

export function discoverManifestFiles(dirs) {
	const out = [];
	const seen = new Set();
	const pushUnique = (p) => {
		const abs = resolve(p);
		if (seen.has(abs)) return;
		seen.add(abs);
		out.push(abs);
	};

	for (const rawDir of dirs) {
		if (!rawDir) continue;
		const dir = resolve(rawDir);
		if (!existsSync(dir)) continue;
		for (const f of listDirManifests(dir)) pushUnique(f);
		for (const ent of readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
			if (!ent.isDirectory()) continue;
			if (ent.name.startsWith(".") || SKIP_DIRS.has(ent.name)) continue;
			for (const f of listDirManifests(join(dir, ent.name))) pushUnique(f);
		}
	}
	return out;
}

function parseBoolEnv(raw) {
	const v = String(raw ?? "").trim().toLowerCase();
	return v === "1" || v === "true";
}

function loadManifestFile(filePath) {
	let parsed;
	try {
		parsed = JSON.parse(readFileSync(filePath, "utf8"));
	} catch (err) {
		throw new Error(`plugin manifest (${filePath}): invalid JSON: ${err?.message ?? err}`);
	}
	return parsePluginManifest(parsed, filePath);
}

export class PluginRegistry {
	constructor({ rootDir = defaultHarnessRoot(), extraDirs = [], includeOptional = false, env = process.env } = {}) {
		this.rootDir = rootDir;
		this.includeOptional = Boolean(includeOptional || parseBoolEnv(env.FACTORY_ENABLE_OPTIONAL_PLUGINS));
		const envDirs = String(env.FACTORY_PLUGIN_DIRS ?? "")
			.split(":")
			.map((d) => d.trim())
			.filter(Boolean);
		this.extraDirs = [...extraDirs, ...envDirs];
		this._byId = new Map();
		this._byHarness = new Map();
		this._byAlias = new Map();
		this._optionalSkipped = new Map();
		this._load();
	}

	_reindex() {
		this._byHarness.clear();
		this._byAlias.clear();
		for (const m of this._byId.values()) {
			this._byHarness.set(m.harness, m);
			for (const alias of m.aliases) {
				this._byAlias.set(alias, m);
			}
		}
	}

	_load() {
		for (const file of discoverManifestFiles([this.rootDir])) {
			const m = loadManifestFile(file);
			const isOptional = m.tier === "optional" || !m.enabled_by_default;
			if (isOptional && !this.includeOptional) {
				this._optionalSkipped.set(m.id, m);
				continue;
			}
			this._byId.set(m.id, m);
		}
		for (const file of discoverManifestFiles(this.extraDirs)) {
			const m = loadManifestFile(file);
			this._optionalSkipped.delete(m.id);
			this._byId.set(m.id, m);
		}
		this._reindex();
	}

	list() {
		return [...this._byId.values()].sort((a, b) => a.id.localeCompare(b.id));
	}

	listOptional() {
		return [...this._optionalSkipped.values()].sort((a, b) => a.id.localeCompare(b.id));
	}

	_findOptional(ref) {
		for (const m of this._optionalSkipped.values()) {
			if (m.id === ref || m.harness === ref || m.aliases.includes(ref)) return m;
		}
		return null;
	}

	resolve(ref) {
		const key = String(ref ?? "").trim();
		if (!key) throw new Error("plugin reference is required");
		const found = this._byId.get(key) || this._byHarness.get(key) || this._byAlias.get(key);
		if (found) return found;
		const skipped = this._findOptional(key);
		if (skipped) {
			throw new Error(
				`plugin "${skipped.id}" is optional and disabled; pass --include-optional or set FACTORY_ENABLE_OPTIONAL_PLUGINS=1`,
			);
		}
		throw new Error(`unknown plugin "${key}"`);
	}

	async loadAdapter(ref) {
		const manifest = this.resolve(ref);
		if (manifest.runtime === "exec") {
			return { runtime: "exec", manifest, command: [manifest.entryPath] };
		}
		const mod = await import(pathToFileURL(manifest.entryPath).href);
		return validatePluginModule(mod, manifest);
	}

	async loadKeeper(ref) {
		const manifest = this.resolve(ref);
		if (!manifest.keeperPath) {
			throw new Error(`plugin "${manifest.id}" has no keeper module`);
		}
		const mod = await import(pathToFileURL(manifest.keeperPath).href);
		return validateKeeperModule(mod, manifest);
	}

	exportFactoryConfig({ images = {}, pluginBin = "/opt/factory-harness/plugin" } = {}) {
		const out = {};
		for (const m of this.list()) {
			const image = images[m.harness] ?? images[m.id] ?? (m.default_image_ref ? images[m.default_image_ref] : undefined);
			if (!image) {
				throw new Error(`missing image mapping for harness "${m.harness}" (plugin "${m.id}")`);
			}
			const optFlags = m.tier === "optional" || !m.enabled_by_default ? ["--include-optional"] : [];
			const entry = {
				image,
				adapter: [pluginBin, "run", m.id, ...optFlags],
			};
			if (m.keeperPath) {
				entry.keeper = [pluginBin, "keeper", m.id, ...optFlags];
			}
			out[m.harness] = entry;
		}
		return out;
	}
}
