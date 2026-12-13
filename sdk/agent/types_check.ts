// Compile-time type check verifying [SDK-006]: tool() helper and type extractors.
import { Agent, tool } from './index.js';
import type { ContentPart, ConfigurationOf, CreateActorOf, InputsOf, StandardSchema } from './index.js';

declare const configSchema: StandardSchema<{ shop: string; tone: 'formal' | 'friendly' }, { shop: string; tone?: 'formal' | 'friendly' }>;
declare const orderSchema: StandardSchema<{ id: string }>;
declare const ticketSchema: StandardSchema<{ from: string; body: string }>;

const lookupOrder = tool({
  description: 'Looks up an order',
  schema: orderSchema,
  retrySafe: true,
  execute: async ({ id }) => `Order ${id}`,
});

const supportAgent = new Agent({
  providers: [{ id: 'anthropic' }, { id: 'openai' }],
  machine: true,
  webSearch: true,
  mcp: true,
  secrets: ['SHOP_KEY'] as const,
  configuration: configSchema,
  instructions: ({ configuration, machine }) => `${configuration.shop} @ ${machine.cwd}`,
  tools: {
    lookup_order: lookupOrder,
  },
  inputs: {
    ticket: {
      schema: ticketSchema,
      handler: (ticket) => [
        { type: 'text', text: JSON.stringify(ticket) },
        { type: 'audio', source: { type: 'base64', mediaType: 'audio/pcm', sampleRate: 16000, data: 'AAA=' } },
      ],
    },
  },
});

type Cfg = ConfigurationOf<typeof supportAgent>;
type Inp = InputsOf<typeof supportAgent>;
type CreateBody = CreateActorOf<typeof supportAgent>;

export const _cfgCheck: Cfg = { shop: 'Acme', tone: 'friendly' };
export const _inpCheck: Inp = { ticket: { from: 'a@b.com', body: 'hi' } };
// @ts-expect-error The input schema still requires a string body when the handler returns audio.
export const _wrongTicket: Inp = { ticket: { from: 'a@b.com', body: 123 } };
export const _createCheck: CreateBody = {
  model: { provider: 'anthropic', id: 'claude-sonnet-4-6', reasoning: 'medium' },
  configuration: { shop: 'Acme' },
  machine: { id: 'mch_1', cwd: '/workspace' },
  secrets: { SHOP_KEY: 'secret' },
};

export const _clips: ContentPart[] = [
  { type: 'video', source: { type: 'base64', mediaType: 'video/mp4', data: 'AAAA' } },
  { type: 'video', source: { type: 'blob', mediaType: 'video/webm', digest: 'abc', size: 3 } },
  // @ts-expect-error video is decoded locally
  { type: 'video', source: { type: 'file_id', id: 'file-abc' } },
  { type: 'audio', source: { type: 'base64', mediaType: 'audio/pcm', sampleRate: 16000, data: 'AAA=' } },
  { type: 'audio', source: { type: 'blob', mediaType: 'audio/wav', digest: 'abc', size: 1024 } },
  // @ts-expect-error PCM requires a sample rate
  { type: 'audio', source: { type: 'base64', mediaType: 'audio/pcm', data: 'AAA=' } },
  // @ts-expect-error remote audio URLs are unsupported
  { type: 'audio', source: { type: 'url', url: 'https://example.org/clip.wav' } },
];

export const _persistent: CreateBody['model'] = { provider: 'openai', id: 'gpt-6.3-astra', reasoningMode: 'persistent' };
// @ts-expect-error Persistent reasoning cannot be combined with fixed effort.
export const _mixed: CreateBody['model'] = { ..._persistent, reasoning: 'high' };
// @ts-expect-error Persistent reasoning is exclusive to Astra.
export const _unsupported: CreateBody['model'] = { ..._persistent, id: 'gpt-6.2-sol' };
