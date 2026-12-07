// Compile-time type check verifying [SDK-006]: tool() helper and type extractors.
import { Agent, tool } from './index.js';
import type { ConfigurationOf, CreateActorOf, InputsOf, StandardSchema } from './index.js';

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
      handler: (t) => `${t.from}: ${t.body}`,
    },
  },
});

type Cfg = ConfigurationOf<typeof supportAgent>;
type Inp = InputsOf<typeof supportAgent>;
type CreateBody = CreateActorOf<typeof supportAgent>;

export const _cfgCheck: Cfg = { shop: 'Acme', tone: 'friendly' };
export const _inpCheck: Inp = { ticket: { from: 'a@b.com', body: 'hi' } };
export const _createCheck: CreateBody = {
  model: { provider: 'anthropic', id: 'claude-sonnet-4-6', reasoning: 'medium' },
  configuration: { shop: 'Acme' },
  machine: { id: 'mch_1', cwd: '/workspace' },
  secrets: { SHOP_KEY: 'secret' },
};
