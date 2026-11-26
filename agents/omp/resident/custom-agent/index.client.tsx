import { useEffect, useState } from 'react';
import { Pressable, ScrollView, Text } from 'react-native';
import { useComposers, usePaseo, useRpc, type PluginButtonContentProps, type PluginClientContext } from '@getpaseo/plugin/client';
import { listDefinitions, providerId, type DefinitionSummary } from './shared/definitions.ts';

const title = '自定义 Agent';

function FocusAgent({ id, close, onError }: { id: string; close(): void; onError(message: string): void }) {
  const [composer] = useComposers({ agentId: id });
  useEffect(() => {
    if (composer) void composer.focus().then(close, error => onError(String(error)));
  }, [composer, close, onError]);
  return null;
}

function Definitions({ workspaceId, theme, layout, close }: PluginButtonContentProps) {
  const list = useRpc(listDefinitions);
  const paseo = usePaseo();
  const [definitions, setDefinitions] = useState<DefinitionSummary[]>();
  const [error, setError] = useState<string>();
  const [opening, setOpening] = useState(false);
  const [agentId, setAgentId] = useState<string>();
  useEffect(() => {
    let current = true;
    list({}).then(
      value => { if (current) setDefinitions(value); },
      reason => { if (current) setError(reason instanceof Error ? reason.message : String(reason)); },
    );
    return () => { current = false; };
  }, [list]);

  async function open(definition: DefinitionSummary) {
    const { configId, revision, name, model } = definition;
    setOpening(true);
    setError(undefined);
    try {
      const agent = await paseo.workspaces.ref(workspaceId).agents.create({
        config: { provider: `${providerId}/${model}`, options: { configId, revision } },
        title: `${name} · v${revision}`,
      });
      setAgentId(agent.id);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : String(reason));
    } finally {
      setOpening(false);
    }
  }

  return (
    <ScrollView style={{ width: layout.compact ? '100%' : 300, maxHeight: 360 }} contentContainerStyle={{ padding: 8, gap: 4 }}>
      {agentId && <FocusAgent id={agentId} close={close} onError={setError} />}
      {error && <Text accessibilityRole="alert" style={{ color: theme.colors.foreground }}>{error}</Text>}
      {!definitions && !error && <Text style={{ color: theme.colors.foreground }}>正在读取本地定义…</Text>}
      {definitions?.length === 0 && <Text style={{ color: theme.colors.foreground }}>本地 agents 目录里没有定义。</Text>}
      {definitions?.map(definition => (
        <Pressable key={`${definition.configId}@${definition.revision}`} accessibilityRole="button" disabled={opening || Boolean(agentId)}
          onPress={() => void open(definition)} style={{ padding: 10, borderRadius: 8, backgroundColor: theme.colors.surface0 }}>
          <Text style={{ color: theme.colors.foreground }}>{definition.name} · v{definition.revision}</Text>
          <Text style={{ color: theme.colors.foregroundMuted }}>{definition.model}</Text>
        </Pressable>
      ))}
    </ScrollView>
  );
}

export default function contribute(client: PluginClientContext) {
  const lifetime = new AbortController();
  const buttons = new Map<string, ReturnType<typeof client.addHeaderButton>>();
  function add(workspaceId: string) {
    if (!buttons.has(workspaceId)) buttons.set(workspaceId, client.addHeaderButton({
      id: 'definitions', workspaceId,
      button: { title, label: title, icon: 'Bot', behavior: { kind: 'popover', Content: Definitions } },
    }));
  }
  function remove(workspaceId: string) {
    buttons.get(workspaceId)?.remove();
    buttons.delete(workspaceId);
  }
  void client.paseo.workspaces.list({ subscribe: {} }).then(async ({ subscription }) => {
    if (lifetime.signal.aborted) return subscription.release();
    subscription.subscribe({
      snapshot({ entries }) {
        const ids = new Set(entries.map(workspace => workspace.id));
        for (const id of buttons.keys()) if (!ids.has(id)) remove(id);
        for (const id of ids) add(id);
      },
      update(message) {
        if (message.type !== 'workspace_update') return;
        const update = message.payload;
        if (update.kind === 'upsert') add(update.workspace.id);
        if (update.kind === 'remove') remove(update.id);
      },
    });
    lifetime.signal.addEventListener('abort', () => { void subscription.release(); }, { once: true });
  }).catch(error => {
    if (!lifetime.signal.aborted) console.error('Cannot observe Paseo workspaces', error);
  });
  return () => {
    lifetime.abort();
    for (const id of buttons.keys()) remove(id);
  };
}
