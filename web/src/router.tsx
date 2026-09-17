import { useSyncExternalStore } from 'react';

// 极简 hash 路由（#137 最小依赖：页面少、嵌套浅，不引入路由库）。
// 形态：#/login、#/containers、#/containers/:id、#/catalog、#/gateway。

function subscribe(onChange: () => void): () => void {
  window.addEventListener('hashchange', onChange);
  return () => window.removeEventListener('hashchange', onChange);
}

function getSnapshot(): string {
  return window.location.hash;
}

/** 当前 hash（含 # 前缀；空 hash 返回空字符串）。hashchange 时触发重渲染。 */
export function useHash(): string {
  return useSyncExternalStore(subscribe, getSnapshot);
}

/** 编程式导航（赋值 hash 触发 hashchange）。path 形如 "/containers"。 */
export function navigate(path: string): void {
  window.location.hash = path;
}
