// Main entrypoint module loaded inside each dynamic workerd isolate (Bundle Protocol v1).
// Imports the deployment bundle as `./__agent__.js`, resolves Symbol.for('acentric.bundle'),
// and wires CallHost.cancelled() into an AbortController passed as `signal`.

import { WorkerEntrypoint } from 'cloudflare:workers';
import * as bundle from './__agent__.js';

const ENTRY = Symbol.for('acentric.bundle');

function entryOf() {
  const exported = 'default' in bundle ? bundle.default : undefined;
  const entry = typeof exported === 'object' && exported !== null ? exported[ENTRY] : undefined;
  if (
    entry === undefined ||
    entry === null ||
    typeof entry.describe !== 'function' ||
    typeof entry.call !== 'function'
  ) {
    throw new Error('The code exports no agent: default export must be `new Agent(...)`');
  }
  return entry;
}

function answered(answer) {
  if (answer && answer.error !== undefined) {
    const error = new Error(answer.error.message);
    error.name = answer.error.name || 'Error';
    throw error;
  }
  return answer?.value;
}

export default class Shim extends WorkerEntrypoint {
  ready() {
    return true;
  }

  describe() {
    try {
      const entry = entryOf();
      return { protocol: entry.protocol, definition: entry.describe() };
    } catch (error) {
      return { error: error instanceof Error ? error.message : String(error) };
    }
  }

  async call(op, context, host) {
    const controller = new AbortController();
    const cancelWatch = host.cancelled().then(
      (ev) => {
        if (ev && ev.aborted) {
          const err = new Error('the call was aborted');
          err.name = 'AbortError';
          controller.abort(err);
        }
      },
      () => {},
    );
    try {
      return await entryOf().call(
        op,
        context,
        {
          secret: async (name) => answered(await host.secret(String(name))),
          file: async (request) => answered(await host.file(request)),
        },
        controller.signal,
      );
    } finally {
      void cancelWatch;
    }
  }
}
