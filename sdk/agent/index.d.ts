export declare const BUNDLE_ENTRY = 'acentric.bundle';
export declare const BUNDLE_PROTOCOL = 1;
export declare const BUNDLE_FILE_PART: number;

export type JsonPrimitive = string | number | boolean | null;
export type Json = JsonPrimitive | readonly Json[] | JsonObject;
export type JsonObject = { readonly [key: string]: Json };

export type Reasoning = 'low' | 'medium' | 'high' | 'xhigh' | 'max';
type PersistentModel = {
  readonly provider: 'openai';
  readonly id: 'gpt-6.3-astra';
  readonly reasoningMode: 'persistent';
  readonly reasoning?: never;
};
type ActorModel = PersistentModel | {
  readonly provider: string;
  readonly id: string;
  readonly reasoning: Reasoning;
  readonly reasoningMode?: never;
};
type SpawnModel<P extends string> = ('openai' extends P ? PersistentModel : never) | {
  readonly provider: P;
  readonly id: string;
  readonly reasoning?: Reasoning;
  readonly reasoningMode?: never;
};

export interface StandardSchemaIssue {
  readonly message: string;
  readonly path?: readonly (PropertyKey | { readonly key: PropertyKey })[];
}

export interface StandardSchemaResult<Output> {
  readonly value?: Output;
  readonly issues?: readonly StandardSchemaIssue[];
}

export interface StandardSchema<Output = unknown, Input = Output> {
  readonly '~standard': {
    readonly version: 1;
    readonly vendor: string;
    readonly validate: (value: unknown) => StandardSchemaResult<Output> | Promise<StandardSchemaResult<Output>>;
    readonly types?: { readonly input: Input; readonly output: Output };
    readonly jsonSchema?: {
      readonly input: (options: { readonly target: string }) => JsonObject;
    };
  };
}

export type OutputOf<S> = S extends StandardSchema<infer O, any> ? O : unknown;
export type InputOf<S> = S extends StandardSchema<any, infer I> ? I : unknown;

export interface ToolSchema<Output extends JsonObject = JsonObject, Input = Output>
  extends StandardSchema<Output, Input> {}

export type MediaSource =
  | { readonly type: 'url'; readonly url: string }
  | { readonly type: 'base64'; readonly mediaType: string; readonly data: string }
  | { readonly type: 'blob'; readonly digest: string; readonly mediaType: string; readonly size: number }
  | { readonly type: 'file_id'; readonly id: string };

type RecordingSource =
  (
    | { readonly type: 'base64'; readonly data: string }
    | { readonly type: 'blob'; readonly digest: string; readonly size: number }
  );

export type VideoSource = RecordingSource & {
  readonly mediaType: 'video/mp4' | 'video/webm';
  readonly sampleRate?: never;
};

export type AudioSource = RecordingSource &
  (
    | { readonly mediaType: 'audio/wav' | 'audio/mpeg' | 'audio/mp4' | 'audio/webm' | 'audio/ogg'; readonly sampleRate?: never }
    | { readonly mediaType: 'audio/pcm'; readonly sampleRate: number }
  );

export type ContentPart =
  | { readonly type: 'video'; readonly source: VideoSource; readonly filename?: string }
  | { readonly type: 'audio'; readonly source: AudioSource; readonly filename?: string }
  | { readonly type: 'text'; readonly text: string }
  | { readonly type: 'image'; readonly source: MediaSource }
  | { readonly type: 'file'; readonly source: MediaSource; readonly filename?: string };

export type Content = string | readonly ContentPart[];

export interface ModelCompaction {
  readonly thresholdTokens?: number;
  readonly retainRecentTokens?: number;
}

export interface ProviderEntry<P extends string = string> {
  readonly id: P;
  readonly compaction?: { readonly [modelId: string]: ModelCompaction };
}

export type AgentProviders<P extends string = string> = readonly [ProviderEntry<P>, ...ProviderEntry<P>[]];

export interface Machine {
  readonly id: string;
  readonly cwd: string;
  read(path: string): Promise<Uint8Array>;
  readText(path: string): Promise<string>;
  write(path: string, data: string | Uint8Array): Promise<void>;
}

export interface ActorMachine {
  readonly id: string;
  readonly cwd: string;
  readonly env?: { readonly [name: string]: string };
}

export interface ActorMcpConfig {
  readonly url: string;
  readonly description?: string;
  readonly headers?: { readonly [name: string]: string };
}

export interface Context<
  TConfig = undefined,
  TMachine extends Machine | null = Machine | null,
  TSecrets extends string = never,
> {
  readonly agent: { readonly id: string; readonly name: string };
  readonly actor: { readonly id: string; readonly name: string | null; readonly externalId: string | null };
  readonly model: ActorModel;
  readonly configuration: TConfig;
  readonly machine: TMachine;
  readonly secrets: { get(name: TSecrets): Promise<string> };
  readonly signal: AbortSignal;
}

export interface InstructionsContext<TConfig = undefined, M extends boolean = false> {
  readonly agent: { readonly id: string; readonly name: string };
  readonly actor: { readonly id: string; readonly name: string | null; readonly externalId: string | null };
  readonly model: ActorModel;
  readonly configuration: TConfig;
  readonly machine: M extends true ? { readonly id: string; readonly cwd: string } : null;
}

export type Instructions<TConfig, M extends boolean> =
  | string
  | ((context: InstructionsContext<TConfig, M>) => string);

export interface Tool<
  S extends ToolSchema = ToolSchema,
  TConfig = unknown,
  TMachine extends Machine | null = Machine | null,
  TSecrets extends string = never,
> {
  readonly description: string;
  readonly schema: S;
  readonly retrySafe?: boolean;
  readonly codemode?: boolean;
  readonly execute: (args: OutputOf<S>, context: Context<TConfig, TMachine, TSecrets>) => Content | Promise<Content>;
}

export interface Input<
  S extends StandardSchema = StandardSchema,
  TConfig = unknown,
  TMachine extends Machine | null = Machine | null,
  TSecrets extends string = never,
> {
  readonly schema: S;
  readonly handler: (payload: OutputOf<S>, context: Context<TConfig, TMachine, TSecrets>) => Content | Promise<Content>;
}

export interface SpawnedActor {
  readonly model: SpawnModel<string>;
  readonly configuration?: JsonObject;
  readonly machine?: ActorMachine | null;
  readonly secrets?: { readonly [name: string]: string };
  readonly mcps?: { readonly [name: string]: ActorMcpConfig };
  readonly inheritMcps?: boolean | readonly string[];
}

export interface Subagent<
  S = undefined,
  TConfig = unknown,
  TMachine extends Machine | null = Machine | null,
  TSecrets extends string = never,
> {
  readonly agent?: string;
  readonly description: string;
  readonly schema?: S;
  readonly create: (
    args: S extends StandardSchema ? OutputOf<S> : undefined,
    context: Context<TConfig, TMachine, TSecrets>,
  ) => SpawnedActor | Promise<SpawnedActor>;
}

export interface AgentOptions<
  P extends string = string,
  M extends boolean = false,
  TSecrets extends readonly string[] = readonly [],
  TConfigSchema extends StandardSchema<JsonObject, any> | undefined = undefined,
  TInputs extends { readonly [type: string]: Input<any, any, any, any> } = {},
> {
  readonly providers: AgentProviders<P>;
  readonly machine?: M;
  readonly webSearch?: boolean;
  readonly mcp?: boolean;
  readonly secrets?: TSecrets;
  readonly configuration?: TConfigSchema;
  readonly instructions: Instructions<
    TConfigSchema extends StandardSchema<infer C, any> ? C : undefined,
    M
  >;
  readonly tools?: {
    readonly [name: string]: Tool<
      any,
      TConfigSchema extends StandardSchema<infer C, any> ? C : undefined,
      M extends true ? Machine : null,
      TSecrets[number]
    >;
  };
  readonly inputs?: TInputs & {
    readonly [type: string]: Input<
      any,
      TConfigSchema extends StandardSchema<infer C, any> ? C : undefined,
      M extends true ? Machine : null,
      TSecrets[number]
    >;
  };
  readonly subagents?: {
    readonly [alias: string]: Subagent<
      any,
      TConfigSchema extends StandardSchema<infer C, any> ? C : undefined,
      M extends true ? Machine : null,
      TSecrets[number]
    >;
  };
}

export declare class InvalidAgent extends Error {
  constructor(message: string);
}

export declare class SecretNotSet extends Error {
  readonly secretName: string;
  constructor(name: string);
}

export declare function tool<
  S extends ToolSchema,
  TConfig = unknown,
  TMachine extends Machine | null = Machine | null,
  TSecrets extends string = never,
>(definition: Tool<S, TConfig, TMachine, TSecrets>): Tool<S, TConfig, TMachine, TSecrets>;

export declare class Agent<
  P extends string = string,
  M extends boolean = false,
  TSecrets extends readonly string[] = readonly [],
  TConfigSchema extends StandardSchema<JsonObject, any> | undefined = undefined,
  TInputs extends { readonly [type: string]: Input<any, any, any, any> } = {},
> {
  readonly _types?: {
    readonly provider: P;
    readonly machine: M;
    readonly secrets: TSecrets[number];
    readonly config: TConfigSchema extends StandardSchema<infer C, any> ? C : undefined;
    readonly configInput: TConfigSchema extends StandardSchema<any, infer CI> ? CI : undefined;
    readonly inputs: { readonly [K in keyof TInputs]: InputOf<TInputs[K]['schema']> };
  };
  constructor(options: AgentOptions<P, M, TSecrets, TConfigSchema, TInputs>);
}

export type ConfigurationOf<A> = A extends Agent<any, any, any, any, any>
  ? NonNullable<A['_types']>['config']
  : never;

export type InputsOf<A> = A extends Agent<any, any, any, any, any>
  ? NonNullable<A['_types']>['inputs']
  : never;

export type CreateActorOf<A> = A extends Agent<infer P, infer M, infer TSecrets, infer TConfigSchema, any>
  ? {
      readonly name?: string;
      readonly externalId?: string;
      readonly version?: number;
      readonly model: SpawnModel<P>;
      readonly accounts?: { readonly [provider: string]: string };
      readonly configuration?: TConfigSchema extends StandardSchema<any, infer CI> ? CI : never;
      readonly machine?: M extends true ? ActorMachine : never;
      readonly secrets?: { readonly [K in TSecrets[number]]?: string };
      readonly mcps?: { readonly [name: string]: ActorMcpConfig };
    }
  : never;
