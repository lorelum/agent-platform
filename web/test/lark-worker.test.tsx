// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { setTimeout as delay } from 'node:timers/promises';
import type * as UI from '../src/shared/ui';
import { afterEach, expect, it, vi } from 'vitest';
import type { Schemas } from '../src/api/client';
import { LarkWorkerPanel } from '../src/features/assembly/LarkWorkerPanel';
import { getWorkerLark, injectWorkerLark, listLarkConfigs } from '../src/features/assembly/lark-api';

vi.mock('../src/features/assembly/lark-api', () => ({ getWorkerLark: vi.fn(), injectWorkerLark: vi.fn(), listLarkConfigs: vi.fn() }));
vi.mock('../src/shared/ui', async (importOriginal) => ({
  ...await importOriginal<typeof UI>(),
  SelectMenu: ({ ariaLabel, value, onChange, disabled, options }: {
    ariaLabel: string; value: string; onChange: (value: string) => void; disabled?: boolean;
    options: { value: string; label: string }[];
  }) => <select aria-label={ariaLabel} value={value} disabled={disabled} onChange={(event) => onChange(event.target.value)}>
    {options.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}
  </select>,
}));
const config = { id: 'lark-example', name: 'Example app', appId: 'cli_example', brand: 'feishu' as const, secretSaved: true, workers: [] };
const host = document.createElement('div');
let root: Root;
let client: QueryClient;
afterEach(async () => { await act(async () => root.unmount()); client.clear(); host.remove(); vi.resetAllMocks(); vi.unstubAllGlobals(); });

it('keeps accepted selection separate from unconfirmed adoption and refreshes after PUT', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.mocked(listLarkConfigs).mockResolvedValue({ items: [config] });
  const unconfigured: Schemas['LarkState'] = { ready: false, busy: false, supported: true, delivery: 'unknown', adoption: 'unknown', user: { status: 'unknown' } };
  vi.mocked(getWorkerLark).mockResolvedValueOnce({ ...unconfigured, selection: config }).mockResolvedValue(unconfigured);
  vi.mocked(injectWorkerLark).mockResolvedValue({ workerId: 'worker-example', configId: '', delivery: 'unknown', adoption: 'unknown' });
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  document.body.append(host); root = createRoot(host);
  const detail: Schemas['ContainerDetail'] = { id: 'worker-example', name: 'Example worker', framework: 'codex', status: 'running', version: 1 };
  await act(async () => root.render(<QueryClientProvider client={client}><MemoryRouter><LarkWorkerPanel detail={detail} /></MemoryRouter></QueryClientProvider>));
  await act(async () => { await delay(10); });
  const accepted = Array.from(host.querySelectorAll('.field')).find((field) => field.querySelector('.field-label')?.textContent === '已接受的选择')!;
  expect(accepted.textContent).toContain(config.appId);
  const select = host.querySelector<HTMLSelectElement>('select[aria-label="目标 Lark 应用"]')!;
  await act(async () => { select.value = ''; select.dispatchEvent(new Event('change', { bubbles: true })); });
  const submit = Array.from(host.querySelectorAll<HTMLButtonElement>('button')).find((button) => button.textContent === '显式移除')!;
  await act(async () => submit.click());
  await act(async () => { await delay(10); });
  expect(host.textContent).toContain('本次请求：投影交付未确认；原生采用未确认');
  expect(accepted.textContent).not.toContain(config.appId);
  expect(accepted.textContent).toContain('未注入');
});
