// @acentric/agent — Web-standard ES module SDK (zero Node built-ins, zero runtime deps).
// Implements Bundle Protocol v1 (Symbol.for('acentric.bundle')).

export const BUNDLE_ENTRY = 'acentric.bundle';
export const BUNDLE_PROTOCOL = 1;
export const BUNDLE_FILE_PART = 8 << 20; // 8 MiB

const ENTRY_SYM = Symbol.for(BUNDLE_ENTRY);
const SECRET_NAME_RE = /^[A-Za-z_][A-Za-z0-9_]{0,127}$/;
const TOOL_NAME_RE = /^[A-Za-z0-9_-]{1,64}$/;
const INPUT_NAME_RE = /^[A-Za-z0-9_.-]{1,64}$/;
const RESERVED_TOOLS = new Set([
  'bash',
  'code',
  'stop',
  'spawn_agent',
  'message_agent',
  'schedule',
  'web_search',
]);
const RESERVED_INPUTS = new Set(['notice', 'agent']);

export class InvalidAgent extends Error {
  constructor(message) {
    super(message);
    this.name = 'InvalidAgent';
  }
}

export class SecretNotSet extends Error {
  constructor(name) {
    super(`secret "${name}" is not set on this actor or agent`);
    this.name = 'SecretNotSet';
    this.secretName = name;
  }
}

export function tool(definition) {
  return definition;
}

export class Agent {
  #spec;

  constructor(spec) {
    if (!spec || typeof spec !== 'object') {
      throw new InvalidAgent('Agent options must be an object');
    }
    this.#spec = spec;
    Object.defineProperty(this, ENTRY_SYM, {
      enumerable: false,
      configurable: false,
      value: Object.freeze({
        protocol: BUNDLE_PROTOCOL,
        describe: () => this.#describe(),
        call: (op, context, host, signal) => this.#call(op, context, host, signal),
      }),
    });
  }

  #describe() {
    const spec = this.#spec;

    if (!Array.isArray(spec.providers) || spec.providers.length === 0) {
      throw new InvalidAgent('providers must be a non-empty array');
    }
    const seenProviders = new Set();
    const providers = spec.providers.map((entry, idx) => {
      if (!entry || typeof entry !== 'object' || typeof entry.id !== 'string' || !entry.id.trim()) {
        throw new InvalidAgent(`providers[${idx}].id must be a non-empty string`);
      }
      if (seenProviders.has(entry.id)) {
        throw new InvalidAgent(`duplicate provider id "${entry.id}"`);
      }
      seenProviders.add(entry.id);
      const out = { id: entry.id };
      if (entry.compaction !== undefined) {
        if (!isPlainObject(entry.compaction)) {
          throw new InvalidAgent(`providers[${idx}].compaction must be an object`);
        }
        const compaction = {};
        for (const [modelId, cfg] of Object.entries(entry.compaction)) {
          if (!isPlainObject(cfg)) {
            throw new InvalidAgent(`providers[${idx}].compaction["${modelId}"] must be an object`);
          }
          const m = {};
          if (cfg.thresholdTokens !== undefined) {
            if (!Number.isInteger(cfg.thresholdTokens) || cfg.thresholdTokens < 0) {
              throw new InvalidAgent(`compaction["${modelId}"].thresholdTokens must be a non-negative integer`);
            }
            m.thresholdTokens = cfg.thresholdTokens;
          }
          if (cfg.retainRecentTokens !== undefined) {
            if (!Number.isInteger(cfg.retainRecentTokens) || cfg.retainRecentTokens < 0) {
              throw new InvalidAgent(`compaction["${modelId}"].retainRecentTokens must be a non-negative integer`);
            }
            m.retainRecentTokens = cfg.retainRecentTokens;
          }
          compaction[modelId] = m;
        }
        out.compaction = compaction;
      }
      return out;
    });

    let instructions;
    if (typeof spec.instructions === 'string') {
      instructions = { kind: 'static', text: spec.instructions };
    } else if (typeof spec.instructions === 'function') {
      instructions = { kind: 'dynamic' };
    } else {
      throw new InvalidAgent('instructions must be a string or a synchronous function');
    }

    const secrets = [];
    if (spec.secrets !== undefined) {
      if (!Array.isArray(spec.secrets)) {
        throw new InvalidAgent('secrets must be an array of secret names');
      }
      const seenSecrets = new Set();
      for (const name of spec.secrets) {
        if (typeof name !== 'string' || !SECRET_NAME_RE.test(name)) {
          throw new InvalidAgent(`invalid secret name "${String(name)}"`);
        }
        if (!seenSecrets.has(name)) {
          seenSecrets.add(name);
          secrets.push(name);
        }
      }
    }

    let configuration = null;
    if (spec.configuration !== undefined) {
      assertStandardSchema(spec.configuration, 'configuration');
      configuration = { schema: extractJSONSchema(spec.configuration) };
    }

    const tools = [];
    if (spec.tools !== undefined) {
      if (!isPlainObject(spec.tools)) {
        throw new InvalidAgent('tools must be a map keyed by tool name');
      }
      for (const [name, def] of Object.entries(spec.tools)) {
        if (!TOOL_NAME_RE.test(name)) {
          throw new InvalidAgent(`invalid tool name "${name}"`);
        }
        if (RESERVED_TOOLS.has(name)) {
          throw new InvalidAgent(`tool name "${name}" is reserved by the harness`);
        }
        if (!def || typeof def !== 'object') {
          throw new InvalidAgent(`tool "${name}" must be an object`);
        }
        if (typeof def.description !== 'string' || !def.description.trim()) {
          throw new InvalidAgent(`tool "${name}" requires a non-empty description`);
        }
        if (typeof def.execute !== 'function') {
          throw new InvalidAgent(`tool "${name}" requires an execute function`);
        }
        assertStandardSchema(def.schema, `tools.${name}.schema`);
        const jsonSchema = extractJSONSchema(def.schema);
        if (!jsonSchema || jsonSchema.type !== 'object') {
          throw new InvalidAgent(`tool "${name}" schema must export a JSON Schema with type: "object"`);
        }
        tools.push({
          name,
          description: def.description,
          schema: jsonSchema,
          retrySafe: Boolean(def.retrySafe),
          codemode: Boolean(def.codemode),
        });
      }
    }

    const inputs = [];
    if (spec.inputs !== undefined) {
      if (!isPlainObject(spec.inputs)) {
        throw new InvalidAgent('inputs must be a map keyed by input type');
      }
      for (const [type, def] of Object.entries(spec.inputs)) {
        if (!INPUT_NAME_RE.test(type)) {
          throw new InvalidAgent(`invalid input type "${type}"`);
        }
        if (RESERVED_INPUTS.has(type)) {
          throw new InvalidAgent(`input type "${type}" is reserved by the engine`);
        }
        if (!def || typeof def !== 'object') {
          throw new InvalidAgent(`input "${type}" must be an object`);
        }
        assertStandardSchema(def.schema, `inputs.${type}.schema`);
        if (typeof def.handler !== 'function') {
          throw new InvalidAgent(`input "${type}" requires a handler function`);
        }
        inputs.push({
          type,
          schema: extractJSONSchema(def.schema),
        });
      }
    }

    const subagents = [];
    if (spec.subagents !== undefined) {
      if (!isPlainObject(spec.subagents)) {
        throw new InvalidAgent('subagents must be a map keyed by alias');
      }
      for (const [alias, def] of Object.entries(spec.subagents)) {
        if (!TOOL_NAME_RE.test(alias)) {
          throw new InvalidAgent(`invalid subagent alias "${alias}"`);
        }
        if (!def || typeof def !== 'object') {
          throw new InvalidAgent(`subagent "${alias}" must be an object`);
        }
        if (typeof def.description !== 'string' || !def.description.trim()) {
          throw new InvalidAgent(`subagent "${alias}" requires a non-empty description`);
        }
        if (typeof def.create !== 'function') {
          throw new InvalidAgent(`subagent "${alias}" requires create, which gives it its model`);
        }
        const agentName = def.agent === undefined ? alias : def.agent;
        if (typeof agentName !== 'string' || !agentName.trim()) {
          throw new InvalidAgent(`subagent "${alias}".agent must be a non-empty string`);
        }
        const entry = {
          alias,
          agent: agentName,
          description: def.description,
          creates: typeof def.create === 'function',
        };
        if (def.schema !== undefined) {
          assertStandardSchema(def.schema, `subagents.${alias}.schema`);
          const jsonSchema = extractJSONSchema(def.schema);
          if (!jsonSchema || jsonSchema.type !== 'object') {
            throw new InvalidAgent(`subagent "${alias}" schema must export a JSON Schema with type: "object"`);
          }
          entry.schema = jsonSchema;
        }
        subagents.push(entry);
      }
    }

    return {
      providers,
      machine: Boolean(spec.machine),
      webSearch: Boolean(spec.webSearch),
      mcp: Boolean(spec.mcp),
      instructions,
      configuration,
      secrets,
      tools,
      inputs,
      subagents,
    };
  }

  async #call(op, context, host, signal) {
    try {
      if (!op || typeof op !== 'object' || typeof op.op !== 'string') {
        return errOutcome('TypeError', 'invalid bundle operation');
      }
      switch (op.op) {
        case 'configuration.validate':
          return await this.#opValidateConfig(op.value);
        case 'instructions.make':
          return this.#opMakeInstructions(context);
        case 'tool.execute':
          return await this.#opExecuteTool(op.name, op.args, context, host, signal);
        case 'input.handle':
          return await this.#opHandleInput(op.type, op.payload, context, host, signal);
        case 'subagent.create':
          return await this.#opCreateSubagent(op.alias, op.params, context, host, signal);
        default:
          return errOutcome('Error', `unknown bundle op "${op.op}"`);
      }
    } catch (error) {
      return toErrOutcome(error);
    }
  }

  async #opValidateConfig(value) {
    const schema = this.#spec.configuration;
    if (schema === undefined) {
      if (value !== null && value !== undefined) {
        return invalidOutcome([{ message: 'this agent does not accept configuration' }]);
      }
      return { ok: true, value: null };
    }
    const candidate = value === null || value === undefined ? {} : value;
    const validated = await runSchema(schema, candidate);
    if (!validated.ok) return validated;
    if (!isJsonObject(validated.value)) {
      return invalidOutcome([{ message: 'configuration output must be a JSON-safe plain object' }]);
    }
    return { ok: true, value: validated.value };
  }

  #opMakeInstructions(context) {
    const instr = this.#spec.instructions;
    if (typeof instr === 'string') {
      return { ok: true, value: instr };
    }
    const instrCtx = Object.freeze({
      agent: context.agent,
      actor: context.actor,
      model: context.model,
      configuration: this.#spec.configuration === undefined ? undefined : context.configuration,
      machine: context.machine ? Object.freeze({ id: context.machine.id, cwd: context.machine.cwd }) : null,
    });
    const out = instr(instrCtx);
    if (out !== null && typeof out === 'object' && typeof out.then === 'function') {
      return errOutcome('TypeError', 'instructions function must be synchronous and cannot return a Promise');
    }
    if (typeof out !== 'string') {
      return errOutcome('TypeError', `instructions function must return a string, got ${typeof out}`);
    }
    return { ok: true, value: out };
  }

  async #opExecuteTool(name, args, context, host, signal) {
    const def = this.#spec.tools?.[name];
    if (!def) {
      return errOutcome('Error', `unknown tool "${name}"`);
    }
    const validated = await runSchema(def.schema, args);
    if (!validated.ok) return validated;
    const runtimeCtx = this.#buildContext(context, host, signal);
    const out = await def.execute(validated.value, runtimeCtx);
    if (!isValidContent(out)) {
      return errOutcome('TypeError', `tool "${name}" must return Content (string or ContentPart[])`);
    }
    return { ok: true, value: out };
  }

  async #opHandleInput(type, payload, context, host, signal) {
    const def = this.#spec.inputs?.[type];
    if (!def) {
      return errOutcome('Error', `unknown input type "${type}"`);
    }
    const validated = await runSchema(def.schema, payload);
    if (!validated.ok) return validated;
    const runtimeCtx = this.#buildContext(context, host, signal);
    const out = await def.handler(validated.value, runtimeCtx);
    if (!isValidContent(out)) {
      return errOutcome('TypeError', `input "${type}" handler must return Content (string or ContentPart[])`);
    }
    return { ok: true, value: out };
  }

  async #opCreateSubagent(alias, params, context, host, signal) {
    const def = this.#spec.subagents?.[alias];
    if (!def) {
      return errOutcome('Error', `unknown subagent alias "${alias}"`);
    }
    let validatedArgs = undefined;
    if (def.schema !== undefined) {
      const validated = await runSchema(def.schema, params);
      if (!validated.ok) return validated;
      validatedArgs = validated.value;
    } else if (params !== null && params !== undefined && !(isPlainObject(params) && Object.keys(params).length === 0)) {
      return invalidOutcome([{ message: `subagent "${alias}" takes no parameters` }]);
    }
    const runtimeCtx = this.#buildContext(context, host, signal);
    const spawned = await def.create(validatedArgs, runtimeCtx);
    if (!isJsonObject(spawned)) {
      return errOutcome('TypeError', `subagent "${alias}".create must return a JSON-safe SpawnedActor object`);
    }
    const model = spawned.model;
    if (!isJsonObject(model) || typeof model.provider !== 'string' || !model.provider.trim() || typeof model.id !== 'string' || !model.id.trim()) {
      return errOutcome('TypeError', `subagent "${alias}".create must return a model with provider and id`);
    }
    if (model.reasoningMode !== undefined && (model.reasoningMode !== 'persistent' || model.reasoning !== undefined)) {
      return errOutcome('TypeError', 'Choose a reasoning level or persistent reasoning for the subagent');
    }
    return { ok: true, value: spawned };
  }

  #buildContext(context, host, signal) {
    const declaredSecrets = new Set(Array.isArray(this.#spec.secrets) ? this.#spec.secrets : []);
    const secrets = Object.freeze({
      async get(name) {
        if (typeof name !== 'string' || !declaredSecrets.has(name)) {
          throw new Error(`secret "${String(name)}" is not declared in agent.secrets`);
        }
        const value = await host.secret(name);
        if (value === undefined || value === null) {
          throw new SecretNotSet(name);
        }
        return value;
      },
    });

    let machine = null;
    if (context.machine) {
      machine = Object.freeze({
        id: context.machine.id,
        cwd: context.machine.cwd,
        read: (path) => readMachineFile(host, path),
        readText: async (path) => new TextDecoder().decode(await readMachineFile(host, path)),
        write: (path, data) => writeMachineFile(host, path, data),
      });
    }

    return Object.freeze({
      agent: context.agent,
      actor: context.actor,
      model: context.model,
      configuration: this.#spec.configuration === undefined ? undefined : context.configuration,
      machine,
      secrets,
      signal: signal ?? new AbortController().signal,
    });
  }
}

async function readMachineFile(host, path) {
  const chunks = [];
  let offset = 0;
  let total = 0;
  while (true) {
    const part = await host.file({ op: 'read', path: String(path), from: offset });
    if (!part) break;
    const bytes = decodeBase64(part.data);
    chunks.push(bytes);
    offset += bytes.length;
    total = part.size;
    if (offset >= total || bytes.length === 0) break;
  }
  const out = new Uint8Array(offset);
  let pos = 0;
  for (const c of chunks) {
    out.set(c, pos);
    pos += c.length;
  }
  return out;
}

async function writeMachineFile(host, path, data) {
  const bytes = typeof data === 'string' ? new TextEncoder().encode(data) : new Uint8Array(data);
  if (bytes.length === 0) {
    await host.file({ op: 'write', path: String(path), from: 0, size: 0, data: '' });
    return;
  }
  for (let from = 0; from < bytes.length; from += BUNDLE_FILE_PART) {
    const slice = bytes.subarray(from, Math.min(from + BUNDLE_FILE_PART, bytes.length));
    await host.file({
      op: 'write',
      path: String(path),
      from,
      size: bytes.length,
      data: encodeBase64(slice),
    });
  }
}

function encodeBase64(bytes) {
  let binary = '';
  const step = 0x8000;
  for (let i = 0; i < bytes.length; i += step) {
    binary += String.fromCharCode(...bytes.subarray(i, i + step));
  }
  return btoa(binary);
}

function decodeBase64(str) {
  if (!str) return new Uint8Array(0);
  const binary = atob(str);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

function assertStandardSchema(schema, label) {
  if (!schema || typeof schema !== 'object' || !schema['~standard'] || typeof schema['~standard'].validate !== 'function') {
    throw new InvalidAgent(`${label} must implement Standard Schema v1 (~standard.validate)`);
  }
}

function extractJSONSchema(schema) {
  const std = schema?.['~standard'];
  if (std?.jsonSchema && typeof std.jsonSchema.input === 'function') {
    return std.jsonSchema.input({ target: 'draft-2020-12' });
  }
  return null;
}

async function runSchema(schema, value) {
  const result = await schema['~standard'].validate(value);
  if (result && Array.isArray(result.issues) && result.issues.length > 0) {
    const issues = result.issues.map((issue) => {
      const out = { message: String(issue.message ?? 'invalid value') };
      if (Array.isArray(issue.path) && issue.path.length > 0) {
        out.path = issue.path.map((seg) => (typeof seg === 'object' && seg !== null && 'key' in seg ? seg.key : seg));
      }
      return out;
    });
    return invalidOutcome(issues);
  }
  return { ok: true, value: result?.value };
}

function isPlainObject(v) {
  if (v === null || typeof v !== 'object' || Array.isArray(v)) return false;
  const proto = Object.getPrototypeOf(v);
  return proto === Object.prototype || proto === null;
}

function isJsonValue(v) {
  if (v === null) return true;
  switch (typeof v) {
    case 'string':
    case 'boolean':
      return true;
    case 'number':
      return Number.isFinite(v);
    case 'object':
      if (Array.isArray(v)) return v.every(isJsonValue);
      if (!isPlainObject(v)) return false;
      return Object.values(v).every(isJsonValue);
    default:
      return false;
  }
}

function isJsonObject(v) {
  return isPlainObject(v) && Object.values(v).every(isJsonValue);
}

function isRecordingSource(kind, source) {
  if (!isPlainObject(source) || source.url !== undefined || source.id !== undefined) return false;
  if (source.type === 'base64') {
    if (source.digest !== undefined || typeof source.data !== 'string' || !source.data.length) return false;
  } else if (source.type === 'blob') {
    if (source.data !== undefined || typeof source.digest !== 'string' || !source.digest.length ||
        !Number.isSafeInteger(source.size) || source.size <= 0) return false;
  } else {
    return false;
  }
  if (kind === 'video') {
    return source.sampleRate === undefined && ['video/mp4', 'video/webm'].includes(source.mediaType);
  }
  if (source.mediaType === 'audio/pcm') {
    return Number.isInteger(source.sampleRate) && source.sampleRate >= 8000 && source.sampleRate <= 48000;
  }
  return source.sampleRate === undefined &&
    ['audio/wav', 'audio/mpeg', 'audio/mp4', 'audio/webm', 'audio/ogg'].includes(source.mediaType);
}

function isValidContent(v) {
  if (typeof v === 'string') return true;
  if (!Array.isArray(v)) return false;
  return v.every((part) => {
    if (!isPlainObject(part)) return false;
    if (part.type === 'text') return typeof part.text === 'string';
    if (part.type === 'audio' || part.type === 'video') {
      return (part.filename === undefined || typeof part.filename === 'string') && isRecordingSource(part.type, part.source);
    }
    if (part.type === 'image' || part.type === 'file') return isPlainObject(part.source) && typeof part.source.type === 'string';
    return false;
  });
}

function invalidOutcome(issues) {
  return { ok: false, kind: 'invalid', issues };
}

function errOutcome(name, message) {
  return { ok: false, kind: 'error', error: { name, message } };
}

function toErrOutcome(error) {
  if (error instanceof Error) {
    return errOutcome(error.name || 'Error', error.message || String(error));
  }
  return errOutcome('Error', String(error));
}
