// OMP 原生配置常量（版本 18.12.6：docs/models.md、config/model-settings.ts、
// config/model-roles.ts、session/settings.ts）。只放页面实际消费的值。

/** 普通加载时的凭据遮罩；保存时同路径的该值表示“保留原 Secret 值”。 */
export const OMP_REDACTED = '__AGENTPLATFORM_REDACTED__';

export const CHAT_ROLE_IDS = [
  'default',
  'smol',
  'slow',
  'vision',
  'plan',
  'commit',
  'tiny',
  'memory',
  'task',
  'advisor',
  'widget',
] as const;

export const KIND_ROLE_IDS = ['image', 'web', 'speech', 'dictation', 'judge'] as const;

/** 原生角色展示名（chat 与 model-kind 两类）。 */
export const ROLE_LABELS: Record<string, string | undefined> = {
  default: '默认',
  smol: '快速',
  slow: '思考',
  vision: '视觉',
  plan: '架构',
  commit: '提交',
  tiny: '极简',
  memory: '记忆',
  task: '子任务',
  advisor: '顾问',
  widget: '小组件',
  image: '图像生成',
  web: '网页搜索',
  speech: '语音合成',
  dictation: '语音转写',
  judge: '判定',
};

/** 聊天角色的思考后缀：`provider/model:<level>`。 */
export const THINKING_LEVELS = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max', 'auto', 'inherit'] as const;

export const MODEL_APIS = [
  'openai-completions',
  'openai-responses',
  'openai-codex-responses',
  'azure-openai-responses',
  'anthropic-messages',
  'bedrock-converse-stream',
  'google-generative-ai',
  'google-gemini-cli',
  'google-vertex',
  'typesafe',
  'openrouter-decisions',
  'openai-decisions',
  'workers-ai-systemone',
] as const;

export const DISCOVERY_TYPES = [
  'openai-models-list',
  'ollama',
  'llama.cpp',
  'lm-studio',
  'proxy',
  'litellm',
  'apple-foundation-models',
] as const;

export const THINKING_MODES = ['effort', 'budget', 'google-level', 'anthropic-adaptive', 'anthropic-budget-effort'] as const;

export const THINKING_EFFORTS = ['minimal', 'low', 'medium', 'high', 'xhigh', 'max'] as const;

/** 新文档初始内容（issue #321 指定：extendedContext / compaction / setupVersion）。 */
export const NEW_CONFIG_YAML = `# OMP config.yml —— 内容真源；表单修改保留注释与未知字段。
setupVersion: 2
extendedContext: true
compaction:
  thresholdTokens: 300000
  methodOrder:
    - soft
`;

export const NEW_MODELS_YAML = `# OMP models.yml —— provider 与显式模型；凭据只由平台 Secret 持久化。
providers: {}
`;

/** 新增显式模型的模板：不是能力探测结果，全部字段可继续修改。 */
export const MODEL_TEMPLATE = {
  reasoning: true,
  contextWindow: 400000,
  maxTokens: 16384,
  thinking: { mode: 'effort', efforts: ['low', 'medium', 'high', 'xhigh', 'max'] },
} as const;
