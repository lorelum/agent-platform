import { useEffect, useState } from 'react';
import { Pressable, ScrollView, Text, View } from 'react-native';
import { useComposers, usePaseo, useRpc, type PluginButtonContentProps, type PluginClientContext } from '@getpaseo/plugin/client';
import { type DefinitionSummary } from '../shared/agent-definition.ts';
import { listDefinitions, providerId, type DefinitionList } from '../shared/definitions.ts';
import agentPlatformLogo from './agentplatform.svg';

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
  const [catalog, setCatalog] = useState<DefinitionList>();
  const [error, setError] = useState<string>();
  const [opening, setOpening] = useState(false);
  const [agentId, setAgentId] = useState<string>();
  useEffect(() => {
    let current = true;
    list({ workspaceId }).then(
      value => { if (current) setCatalog(value); },
      reason => { if (current) setError(reason instanceof Error ? reason.message : String(reason)); },
    );
    return () => { current = false; };
  }, [list, workspaceId]);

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
    // Paseo 0.17.4 wraps the popover body in 12px of padding. Keep a 4px inset.
    <ScrollView style={{ margin: -8, maxHeight: 280 }}>
      {agentId && <FocusAgent id={agentId} close={close} onError={setError} />}
      {error && <Text accessibilityRole="alert" style={{ color: theme.colors.foreground, padding: 6 }}>{error}</Text>}
      {!catalog && !error && <Text style={{ color: theme.colors.foregroundMuted, padding: 6 }}>正在读取定义…</Text>}
      {catalog?.definitions.length === 0 && catalog.unavailable.length === 0 &&
        <Text style={{ color: theme.colors.foregroundMuted, padding: 6 }}>此主机没有 Agent 定义</Text>}
      {catalog?.definitions.map(definition => (
        <Pressable key={`${definition.configId}@${definition.revision}`} accessibilityRole="button"
          accessibilityLabel={`${definition.name} · v${definition.revision}, ${definition.model}`}
          disabled={opening || Boolean(agentId)} onPress={() => void open(definition)}
          style={({ hovered, pressed }: { hovered?: boolean; pressed: boolean }) => ({
            flexDirection: 'row', alignItems: 'center', gap: 6, paddingVertical: 2, paddingHorizontal: 4,
            backgroundColor: hovered || pressed ? theme.colors.surface2 : 'transparent',
          })}>
          <View style={{ flex: 1, minWidth: 0 }}>
            <Text numberOfLines={1} style={{ color: theme.colors.foreground, fontSize: 13 }}>{definition.name}</Text>
            <Text numberOfLines={1} style={{ color: theme.colors.foregroundMuted, fontSize: 11 }}>{definition.model}</Text>
          </View>
          <Text style={{ color: theme.colors.foregroundMuted, fontSize: 11 }}>v{definition.revision}</Text>
        </Pressable>
      ))}
      {catalog?.unavailable.map(({ configId, revision, message }) => (
        <View key={`${configId}@${revision}`} style={{ padding: 4 }}>
          <Text style={{ color: theme.colors.foreground }}>{configId} · v{revision} 无法读取</Text>
          <Text style={{ color: theme.colors.foregroundMuted, fontSize: 11 }}>{message}</Text>
        </View>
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
      button: { title, label: title, icon: { svg: agentPlatformLogo }, behavior: { kind: 'popover', Content: Definitions } },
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
