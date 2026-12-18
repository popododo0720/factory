import { createInterface } from "node:readline";

const REFRESH_KEYS = new Set(["refresh_token", "refreshToken", "refresh"]);

export function stripRefreshKeys(value) {
	if (Array.isArray(value)) return value.map(stripRefreshKeys);
	if (!value || typeof value !== "object") return value;
	const out = {};
	for (const [k, v] of Object.entries(value)) {
		if (REFRESH_KEYS.has(k)) continue;
		out[k] = stripRefreshKeys(v);
	}
	return out;
}

export function keeperRecordKey(rec) {
	if (rec.type === "needs_login") return `needs_login:${rec.why ?? ""}`;
	return `credential:${rec.valid_until}:${JSON.stringify(rec.credential)}`;
}

export function evaluateKeeperRead(res, nowMs = Date.now()) {
	if (!res || res.kind !== "credential" || !res.credential || typeof res.credential !== "object") {
		return { type: "needs_login", why: String(res?.why || "missing credentials") };
	}
	const vuMs = Date.parse(res.valid_until ?? "");
	if (!Number.isFinite(vuMs)) {
		return { type: "needs_login", why: "invalid credential expiry" };
	}
	if (vuMs <= nowMs) {
		return { type: "needs_login", why: "credential expired" };
	}
	const cleaned = stripRefreshKeys(res.credential);
	if (!cleaned || Object.keys(cleaned).length === 0) {
		return { type: "needs_login", why: "empty credential after removing refresh tokens" };
	}
	return {
		type: "credential",
		credential: cleaned,
		valid_until: new Date(vuMs).toISOString(),
	};
}

export async function runKeeper({
	readCred,
	pollMs = 5000,
	refreshBeforeMs = 600_000,
	env = process.env,
	stdout = process.stdout,
	stdin = process.stdin,
}) {
	const rawOut = stdout.write.bind(stdout);
	let lastKey = "";
	let lastVuMs = 0;
	let stopped = false;

	const emitRecord = (rec) => {
		rawOut(`${JSON.stringify(rec)}\n`);
	};

	const pollOnce = async () => {
		let res;
		try {
			res = await readCred(env);
		} catch (err) {
			res = { kind: "needs_login", why: err?.message ?? String(err) };
		}
		const rec = evaluateKeeperRead(res);
		const key = keeperRecordKey(rec);
		const now = Date.now();
		const nearExpiry = rec.type === "credential" && Date.parse(rec.valid_until) - now <= refreshBeforeMs;
		if (key !== lastKey || (nearExpiry && Date.parse(rec.valid_until) !== lastVuMs)) {
			lastKey = key;
			lastVuMs = rec.type === "credential" ? Date.parse(rec.valid_until) : 0;
			emitRecord(rec);
		}
	};

	await pollOnce();

	await new Promise((resolve) => {
		const stop = () => {
			if (stopped) return;
			stopped = true;
			clearInterval(timer);
			process.off("SIGTERM", stop);
			process.off("SIGINT", stop);
			resolve();
		};
		const timer = setInterval(() => {
			if (!stopped) void pollOnce();
		}, pollMs);
		timer.unref?.();
		process.on("SIGTERM", stop);
		process.on("SIGINT", stop);
		if (stdin) {
			const rl = createInterface({ input: stdin });
			rl.on("close", stop);
		}
	});
}
