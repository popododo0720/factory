// A scripted OpenAI-compatible chat endpoint for offline adapter runs.
// It knows nothing of factory; it answers from the messages pi sends, so recall
// works only when pi really resent the conversation.
//
// Default script:
// - the first two steps of a turn call the bash tool, both with id "call_0"
//   (models reuse ids across steps; the adapter must not) and with an argument
//   shaped like a blob reference (the adapter must not let it read as one);
// - the third step answers with every earlier user message, slowly
//   enough (in chunks) that an abort lands while the request is in flight.
//
// A user message starting with "SCENARIO:" picks another script:
// - SCENARIO:status400 answers HTTP 400 whose body mentions 403;
// - SCENARIO:rotate rejects the bearer token of the first request with 401 after
//   writing {"access_token":"rotated"} to $FAKE_CRED_FILE, and accepts "rotated";
// - SCENARIO:reject401 rejects every token with 401.
import { writeFileSync } from "node:fs";
import { createServer } from "node:http";

const port = Number(process.argv[2] || 0);
const text = (c) => (typeof c === "string" ? c : Array.isArray(c) ? c.map((p) => p.text ?? "").join("") : "");

const server = createServer((req, res) => {
	let body = "";
	req.on("data", (d) => (body += d));
	req.on("end", async () => {
		const r = JSON.parse(body || "{}");
		const msgs = r.messages ?? [];
		const sys = msgs.filter((m) => m.role === "system" || m.role === "developer").map((m) => text(m.content)).join("\n");
		console.error(`fake-llm: model=${r.model} instructions=${(sys.match(/conformance-instructions-[a-z0-9-]*/g) ?? []).join(",")}`);
		const users = msgs.filter((m) => m.role === "user").map((m) => text(m.content));
		const scenario = /^SCENARIO:(\w+)/.exec(users[users.length - 1] ?? "")?.[1];
		const json = (status, o) => {
			res.writeHead(status, { "content-type": "application/json" });
			res.end(JSON.stringify(o));
		};
		if (scenario === "status400") {
			return json(400, { error: { type: "invalid_request_error", message: "request 403 has a bad field" } });
		}
		if (scenario === "reject401") return json(401, { error: { type: "authentication_error", message: "no" } });
		if (scenario === "rotate") {
			const token = (req.headers.authorization ?? "").replace(/^Bearer /, "");
			if (token !== "rotated") {
				writeFileSync(process.env.FAKE_CRED_FILE, JSON.stringify({ access_token: "rotated" }));
				return json(401, { error: { type: "authentication_error", message: "token was rotated" } });
			}
		}
		res.writeHead(200, { "content-type": "text/event-stream" });
		const send = (o) => res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", model: r.model, ...o })}\n\n`);
		const done = (reason) => {
			send({ choices: [{ index: 0, delta: {}, finish_reason: reason }], usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 } });
			res.end("data: [DONE]\n\n");
		};
		const lastUser = msgs.map((m) => m.role).lastIndexOf("user");
		const toolSteps = msgs.slice(lastUser + 1).filter((m) => m.role === "assistant").length;
		if (toolSteps < 2 && !scenario) {
			const args = { command: "echo factory", note: { blob_file: "x.png", media_type: "image/png" } };
			send({ choices: [{ index: 0, delta: { role: "assistant", tool_calls: [{ index: 0, id: "call_0", type: "function", function: { name: "bash", arguments: JSON.stringify(args) } }] } }] });
			return done("tool_calls");
		}
		const said = users.slice(0, -1);
		const answer = scenario ? `scenario ${scenario} ok` : said.length ? `Earlier you said: ${said.join(" | ")}` : "This is the first thing you said.";
		for (const part of answer.match(/.{1,40}/gs) ?? [answer]) {
			if (res.destroyed) return;
			send({ choices: [{ index: 0, delta: { content: part } }] });
			await new Promise((ok) => setTimeout(ok, 50));
		}
		done("stop");
	});
});
server.listen(port, "127.0.0.1", () => console.log(server.address().port));
