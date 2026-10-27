// @vitest-environment jsdom
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { expect, it, vi } from 'vitest';
import App from '../src/App';

it('uses the shared popup for appearance and applies the selected theme', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === '/v1/auth/session') return new Response(null, { status: 204 });
    if (path.startsWith('/v1/containers')) return Response.json({ items: [], next_page_token: '' });
    throw new Error(`Unexpected request: ${path}`);
  }));
  const previousTheme = localStorage.getItem('ap-theme');
  const previousDataset = document.documentElement.dataset.theme;
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  try {
    await act(async () => {
      root.render(<App />);
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    const appearance = host.querySelector<HTMLButtonElement>('[aria-label="外观"]');
    expect(appearance?.tagName).toBe('BUTTON');
    await act(async () => appearance!.click());
    expect(document.querySelector('.picker-popup')).not.toBeNull();
    const options = [...document.querySelectorAll<HTMLElement>('[role="option"]')];
    expect(options.map((option) => option.textContent)).toEqual(['跟随系统', '浅色', '深色']);
    await act(async () => options[2].click());
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(localStorage.getItem('ap-theme')).toBe('dark');
    expect(appearance!.textContent).toBe('深色');
  } finally {
    await act(async () => root.unmount());
    host.remove();
    if (previousTheme === null) localStorage.removeItem('ap-theme');
    else localStorage.setItem('ap-theme', previousTheme);
    if (previousDataset === undefined) delete document.documentElement.dataset.theme;
    else document.documentElement.dataset.theme = previousDataset;
    vi.unstubAllGlobals();
  }
});
