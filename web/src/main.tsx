import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import App from './App';
import './styles.css';

localStorage.removeItem('ap-console-token');
const theme = localStorage.getItem('ap-theme') ?? 'system';
document.documentElement.dataset.theme =
  theme === 'system' ? (window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light') : theme;

const rootEl = document.getElementById('root');
if (!rootEl) {
  // fail-closed：宿主 index.html 缺 #root 属构建产物损坏，不静默
  throw new Error('root element #root not found');
}

createRoot(rootEl).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
