// Serves the TypeScript SDK's in-memory mock of the Sandbox API over HTTP,
// so the Go client can be tested against it.
//
// The mock (packages/vercel-sandbox-mock in github.com/vercel/sandbox) is a
// `fetch` drop-in, not a server. This file wraps it in one: each incoming
// request is handed to the mock's fetch and its Response is sent back.
//
// Run with bun:  SANDBOX_MOCK_DIR=/path/to/vercel-sandbox-mock bun bridge.ts
// It prints "listening <port>" once ready.

const mockDir = process.env.SANDBOX_MOCK_DIR;
if (!mockDir) {
  console.error("SANDBOX_MOCK_DIR is not set");
  process.exit(2);
}

const { MockServer } = await import(`${mockDir}/src/server/mock-server.ts`);
const mock = new MockServer();

const server = Bun.serve({
  port: 0,
  hostname: "127.0.0.1",
  idleTimeout: 0,
  async fetch(req: Request): Promise<Response> {
    // The mock reads JSON bodies as strings and uploads as bytes.
    let body: string | Buffer | undefined;
    if (req.method !== "GET" && req.method !== "HEAD") {
      const raw = Buffer.from(await req.arrayBuffer());
      const type = req.headers.get("content-type") ?? "";
      body = type.includes("application/gzip") ? raw : raw.toString("utf8");
    }
    try {
      return await mock.fetch(req.url, {
        method: req.method,
        headers: req.headers,
        body,
        signal: req.signal,
      });
    } catch (err) {
      if (req.signal.aborted) return new Response(null, { status: 499 });
      console.error("mock failed:", req.method, new URL(req.url).pathname, err);
      return Response.json(
        { error: { code: "mock_bridge_error", message: String(err) } },
        { status: 500 },
      );
    }
  },
});

console.log(`listening ${server.port}`);
