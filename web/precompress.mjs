import { readdirSync, readFileSync, writeFileSync } from 'node:fs';
import { brotliCompressSync, gzipSync } from 'node:zlib';

const assets = new URL('./dist/assets/', import.meta.url);
for (const name of readdirSync(assets, { recursive: true })) {
  if (!/\.(js|css|svg|json|html|txt)$/.test(name)) continue;
  const source = readFileSync(new URL(name, assets));
  for (const [suffix, data] of [['.br', brotliCompressSync(source)], ['.gz', gzipSync(source, { level: 9 })]]) {
    if (data.length < source.length) writeFileSync(new URL(name + suffix, assets), data);
  }
}
