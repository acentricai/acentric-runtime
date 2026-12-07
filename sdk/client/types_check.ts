// Compile-time type check verifying [CLI-002]: acentric.agent<typeof supportAgent>('support')
// derives createActor() and send() types cleanly from an Agent definition.
import { createClient } from './index.js';
import type { Agent, Input, StandardSchema } from '../agent/index.js';

declare const cfgSchema: StandardSchema<{ shop: string }, { shop: string }>;
declare const ticketSchema: StandardSchema<{ from: string; subject: string }>;

declare const supportAgent: Agent<
  'anthropic' | 'openai',
  false,
  readonly ['SHOP_KEY'],
  typeof cfgSchema,
  { readonly ticket: Input<typeof ticketSchema, { shop: string }, null, 'SHOP_KEY'> }
>;

const client = createClient({ baseUrl: 'http://127.0.0.1:8080', token: 'ac_test' });
const support = client.agent<typeof supportAgent>('support');

export async function _typeCheck() {
  const { actor } = await support.createActor({
    externalId: 'shop:acme',
    model: { provider: 'anthropic', id: 'claude-sonnet-4-6', reasoning: 'medium' },
    configuration: { shop: 'Acme' },
    secrets: { SHOP_KEY: 'secret' },
  });
  await support.send(actor.id, 'ticket', { from: 'sam@example.com', subject: 'Hello' }, { externalId: 't1' });
}
