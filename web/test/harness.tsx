import { act, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider, type RouteObject } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { vi } from 'vitest';
import { ToastProvider } from '@/components/Feedback';
import { AssemblyFeedback } from '@/app/AssemblyFeedback';

export type MountedApp = {
  host: HTMLDivElement;
  root: Root;
  client: QueryClient;
  router: ReturnType<typeof createMemoryRouter>;
  unmount: () => Promise<void>;
};

export function createTestQueryClient() {
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, staleTime: Infinity },
      mutations: { retry: false },
    },
  });
  client.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  return client;
}

export async function mountRoute(
  element: ReactNode,
  options: {
    client?: QueryClient;
    routes?: RouteObject[];
    initialEntries?: string[];
    withToast?: boolean;
    withActivity?: boolean;
    activityStorageKey?: string;
    scope?: 'owned' | 'management';
  } = {},
): Promise<MountedApp> {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  const client = options.client ?? createTestQueryClient();

  let wrapped = element;
  if (options.withActivity) {
    wrapped = (
      <AssemblyFeedback
        scope={options.scope ?? 'owned'}
        pageClient={client}
        storageKey={options.activityStorageKey}
      >
        {wrapped}
      </AssemblyFeedback>
    );
  }
  if (options.withToast) {
    wrapped = <ToastProvider>{wrapped}</ToastProvider>;
  }

  const routes = options.routes ?? [{ path: '/', element: wrapped }];
  const router = createMemoryRouter(routes, {
    initialEntries: options.initialEntries ?? ['/'],
  });

  await act(async () => {
    root.render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });

  return {
    host,
    root,
    client,
    router,
    async unmount() {
      await act(async () => root.unmount());
      router.dispose();
      client.clear();
      host.remove();
    },
  };
}

export async function clickElement(element: HTMLElement) {
  await act(async () => {
    element.click();
  });
}

export function findButton(text: string, root: ParentNode = document): HTMLButtonElement {
  const item = [...root.querySelectorAll<HTMLButtonElement>('button')].find(
    (btn) => btn.textContent?.trim() === text,
  );
  if (!item) throw new Error(`Missing button: ${text}`);
  return item;
}

export async function setInputValue(
  element: HTMLInputElement | HTMLTextAreaElement,
  value: string,
) {
  await act(async () => {
    const proto =
      element instanceof HTMLTextAreaElement
        ? HTMLTextAreaElement.prototype
        : HTMLInputElement.prototype;
    Object.getOwnPropertyDescriptor(proto, 'value')!.set!.call(element, value);
    element.dispatchEvent(new Event('input', { bubbles: true }));
    element.dispatchEvent(new Event('change', { bubbles: true }));
  });
}

export async function flush(ms = 15) {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, ms));
  });
}
