import type { Page, Route } from '@playwright/test';

/**
 * Handler for one Connect method: receives the decoded request message and
 * returns the JSON response message, a {@link ConnectFailure} or, for server
 * streams, a {@link ConnectStream}.
 */
export type ConnectHandler = (body: unknown) => unknown;

/** A Connect error answer, in the JSON form of the Connect protocol. */
export class ConnectFailure {
  constructor(
    readonly code: string,
    readonly message: string,
    readonly status: number,
  ) {}
}

/**
 * The answer of a server-streaming method: the messages in order, then the
 * end of the stream, optionally with an error. The stream ends right after
 * the last message, as if the panel closed it.
 */
export class ConnectStream {
  constructor(
    readonly messages: readonly unknown[],
    readonly error?: { code: string; message: string },
  ) {}
}

const STREAM_CONTENT_TYPE = 'application/connect+json';
/** Envelope flag of the last frame of a Connect stream. */
const END_STREAM = 0b10;

function frame(flags: number, payload: unknown): Buffer {
  const data = Buffer.from(JSON.stringify(payload));
  const head = Buffer.alloc(5);
  head.writeUInt8(flags, 0);
  head.writeUInt32BE(data.length, 1);
  return Buffer.concat([head, data]);
}

/** Reads the first enveloped message of a Connect streaming request body. */
function decodeEnvelope(body: Buffer | null): unknown {
  if (!body || body.length < 5) {
    return undefined;
  }
  const length = body.readUInt32BE(1);
  return JSON.parse(body.subarray(5, 5 + length).toString('utf8'));
}

/**
 * Mocks Connect calls of the panel API, unary and server-streaming.
 * `handlers` maps "Service/Method" (e.g. "AuthService/Login") to a handler;
 * unknown methods answer "unimplemented".
 */
export async function mockConnect(page: Page, handlers: Record<string, ConnectHandler>): Promise<void> {
  await page.route('**/zenitdeck.api.v1.*/*', async (route: Route) => {
    const request = route.request();
    const url = new URL(request.url());
    const method = url.pathname.replace(/^\/zenitdeck\.api\.v1\./, '');
    const streaming = (request.headers()['content-type'] ?? '').startsWith(STREAM_CONTENT_TYPE);
    const handler = handlers[method];
    const body = streaming ? decodeEnvelope(request.postDataBuffer()) : request.postDataJSON();
    const result = handler
      ? handler(body)
      : new ConnectFailure('unimplemented', `no mock for ${method}`, 501);

    if (streaming) {
      const stream =
        result instanceof ConnectStream
          ? result
          : result instanceof ConnectFailure
            ? new ConnectStream([], { code: result.code, message: result.message })
            : new ConnectStream([result]);
      const frames = stream.messages.map((m) => frame(0, m));
      frames.push(frame(END_STREAM, stream.error ? { error: stream.error } : {}));
      await route.fulfill({ status: 200, contentType: STREAM_CONTENT_TYPE, body: Buffer.concat(frames) });
      return;
    }
    if (result instanceof ConnectFailure) {
      await route.fulfill({
        status: result.status,
        contentType: 'application/json',
        body: JSON.stringify({ code: result.code, message: result.message }),
      });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(result) });
  });
}
