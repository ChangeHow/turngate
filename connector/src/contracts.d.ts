export type Vendor = 'gpt' | 'glm' | 'deepseek';
export type Fetch = (input: string, init: RequestInit) => Promise<Response>;
export type Close = () => Promise<void>;
export type UnknownObject = Record<string, unknown>;

export interface UsageWindow {
  usedPercent: number | null;
  windowSeconds?: number;
  resetAt?: number;
  valueLabel?: string;
  value?: { kind: 'requests'; count: number };
}

export interface UsageResult {
  ok: boolean;
  configured: boolean;
  planLabel?: string | null;
  error?: string;
  usage: { windows: Record<string, UsageWindow> } | null;
}

export type QuotaResult = { ok: true; data: UsageResult } | { ok: false; error: { message: string } };

export interface DisplayModel {
  vendor: Vendor;
  id: string;
  name: string;
  limit: { context: number; output: number };
  hidden?: boolean;
  alias?: string;
  context?: number;
}

export interface ModelStatus {
  connected: boolean;
  retrying?: boolean;
  models: DisplayModel[];
  warning?: string;
  error?: string;
}

export interface DayTotals {
  Calls: number;
  Measured: number;
  Failures: number;
  Interrupted: number;
  Input: number;
  Output: number;
  Cached: number;
}

export interface Quota {
  label: string;
  status: string;
  windows: Record<string, UsageWindow>;
}

export interface Today {
  today: DayTotals | null;
  unsaved: boolean;
}

export interface Activity {
  days: { date: string; value: number; known: boolean; tokens: number | null; measured?: number }[] | null;
}

export interface Sample {
  tokens: number | null;
  metrics: (number | null)[];
}
export interface Week {
  days: { date: string; vendors: Partial<Record<Vendor, Sample>> }[] | null;
  unsaved: boolean;
  separate?: boolean;
}
export interface VendorReport extends Sample {
  medianQPM: number | null;
  buckets: { start: string; end: string; metrics: (number | null)[] }[];
  unsaved: boolean;
}
export interface ModelReport {
  items: { id: string; name?: string; tokens: number; metrics: (number | null)[] }[];
  unattributed: number | null;
  unsaved: boolean;
}
export type DetailResult<T> = { report: T | null };
export interface ToolDay {
  date: string;
  requests: number;
  complete: number;
  partial: number;
  unavailable: number;
  unsupported: number;
  pending: number;
  untracked: number;
  withTools: number;
  multiple: number;
  calls: Record<string, number>;
  skills?: Record<string, number>;
  skillNamesRecorded?: number;
  models: Record<string, number>;
}
export interface Tools {
  tools: ToolDay[] | null;
  unsaved: boolean;
}
export interface PageResponses {
  '/tools': Tools;
  '/week': Week;
  '/week/vendor': DetailResult<VendorReport>;
  '/week/models': DetailResult<ModelReport>;
  '/export': { file: string };
  '/status': ModelStatus;
  '/refresh': ModelStatus;
  '/edit': ModelStatus;
  '/quotas': { quotas: Quota[]; ageMs?: number };
  '/today': Today;
  '/activity': Activity & { summary: Today; ageMs?: number };
}

export type PagePath = keyof PageResponses;
export type PageRequest = <P extends PagePath>(path: P, body?: UnknownObject) => Promise<PageResponses[P]>;

export interface ModelVariant {
  id: string;
  settings?: UnknownObject;
  body?: UnknownObject;
}

export interface ModelRef {
  providerID: string;
  id: string;
  variant?: string;
}

export interface ToolCall {
  tool: string;
  sessionID: string;
  messageID: string;
  input: unknown;
}

type SessionEnd = 'session.execution.succeeded' | 'session.execution.failed' | 'session.execution.interrupted' | 'session.deleted';

export interface Model {
  id: string;
  modelID: string;
  providerID: string;
  package: string;
  name: string;
  family?: string;
  type?: string;
  enabled?: boolean;
  status?: string;
  cost?: readonly unknown[];
  time: { released: number; [field: string]: unknown };
  limit: { context: number; output: number; [field: string]: unknown };
  capabilities: { tools: boolean; input: readonly string[]; output: readonly string[]; [field: string]: unknown };
  compatibility?: { reasoningField: string; maxTokensField: string };
  settings?: UnknownObject;
  body?: UnknownObject;
  variants: readonly ModelVariant[];
  experimental?: { defaultVariant?: string };
}

export interface Provider {
  info: {
    id: string;
    name: string;
    activation: 'auto';
    integrationID: string;
    package: string;
    settings: { baseURL: string; transport: 'http'; encoding: 'none' };
  };
  models: Model[];
  sourceConnection?: { type: 'env'; name: string };
}

export interface Registration {
  dispose(): Promise<void>;
}

export interface ProviderEditor {
  get(id: string): { models: ReadonlyMap<string, Model> } | undefined;
  add(provider: Provider): void;
}

// The narrow V2 surface this plugin consumes. Runtime contracts are also checked against the host SDK.
export interface PluginContext {
  app: { version: string };
  agent: { get(input: { agentID: string }): Promise<{ data: { model?: ModelRef } }> };
  tool: {
    hook?(name: 'execute.before', callback: (event: ToolCall) => Promise<void>): Promise<Registration | void>;
    hook?(name: 'execute.after', callback: (event: ToolCall & { status: string }) => void): Promise<Registration | void>;
    transform(callback: (editor: { add(definition: {
      name: string;
      description: string;
      options: { codemode: true; pinned: false };
      input: { type: 'object'; properties: UnknownObject; additionalProperties: false };
      execute(input: unknown): Promise<{ content: string }>;
    }): void }) => void): Promise<Registration | void>;
  };
  options?: Record<string, unknown>;
  integration: {
    transform(callback: (editor: {
      method: { update(input: { integrationID: string; method: { type: 'env'; names: string[] } }): void };
      update(id: string, edit: (item: { name: string }) => void): void;
    }) => void): Promise<Registration | void>;
  };
  provider: {
    transform(callback: (editor: ProviderEditor) => void): Promise<Registration | void>;
    reload(): Promise<void>;
  };
  model: { list(): Promise<{ data: readonly Model[] }> };
  event: {
    subscribe(options: { types: ('model.updated' | SessionEnd)[]; signal: AbortSignal }):
      AsyncIterable<{ type: 'model.updated' } | { type: SessionEnd; data: { sessionID: string } }>;
  };
  session: {
    get(input: { sessionID: string }): Promise<{ model?: ModelRef; agent?: string }>;
    context(input: { sessionID: string }): Promise<readonly { id: string; type: string; model?: ModelRef }[]>;
    hook(name: 'context', callback: (event: {
      sessionID: string; model: ModelRef; system: { type: 'text'; text: string }[];
    }) => void): Promise<Registration | void>;
    hook(name: 'retry', callback: (event: { decision: { retry: false } | { retry: true; delay: number } }) => void,
      options: { providerID: string }): Promise<Registration | void>;
  };
  shell: {
    hook(name: 'create.before', callback: (event: { env: Record<string, string | undefined> }) => void): Promise<Registration | void>;
  };
}
