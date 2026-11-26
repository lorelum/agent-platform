import { useEffect, useState } from 'react';
import { Pressable, ScrollView, Text } from 'react-native';
import { usePaseo, useRpc, type PluginClientContext, type PluginWorkspacePanelProps } from '@getpaseo/plugin/client';
import { listDefinitions, providerId, type DefinitionSummary } from './shared/definitions.ts';

const title = '新建自定义 Agent';

function Definitions({ workspaceId, theme, host, navigation }: PluginWorkspacePanelProps) {
  const list = useRpc(listDefinitions);
  const paseo = usePaseo();
  const [definitions, setDefinitions] = useState<DefinitionSummary[]>();
  const [error, setError] = useState<string>();
  const [opening, setOpening] = useState(false);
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
      navigation?.openAgent({ agentId: agent.id, serverId: host.id });
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : String(reason));
    } finally {
      setOpening(false);
    }
  }

  return (
    <ScrollView contentContainerStyle={{ padding: 16, gap: 8 }}>
      {error && <Text accessibilityRole="alert" style={{ color: theme.colors.foreground }}>{error}</Text>}
      {!definitions && !error && <Text style={{ color: theme.colors.foreground }}>正在读取本地定义…</Text>}
      {definitions?.length === 0 && <Text style={{ color: theme.colors.foreground }}>本地 agents 目录里没有定义。</Text>}
      {definitions?.map(definition => (
        <Pressable key={`${definition.configId}@${definition.revision}`} accessibilityRole="button" disabled={opening}
          onPress={() => void open(definition)} style={{ padding: 12, borderRadius: 8, backgroundColor: theme.colors.surface0 }}>
          <Text style={{ color: theme.colors.foreground }}>{definition.name} · v{definition.revision}</Text>
          <Text style={{ color: theme.colors.foregroundMuted }}>{definition.model}</Text>
        </Pressable>
      ))}
    </ScrollView>
  );
}

export default function contribute(client: PluginClientContext) {
  const panel = client.addWorkspacePanel({ id: 'definitions', title, icon: 'Bot', context: 'workspace', Component: Definitions });
  const command = client.addCommandCenterItem({ id: 'open-definitions', title, icon: 'Bot', context: 'workspace',
    onSelect({ openPanel }) { openPanel('definitions'); } });
  return () => { command(); panel(); };
}
