/**
 * agent-runtime 入口（TS 会话面）
 *
 * 被 Go 编排面 spawn，经 NDJSON stdio IPC 通信（ipc/ipc.schema.json）。
 * 启动即发 runtime.ready；注册 ping 供 Go 健康检查。
 * P1.5 骨架：只实现 IPC 边界 + ping；codex 会话（session/*）P2 接。
 */

import { IpcServer } from './ipc/index.js';

const VERSION = '0.1.0';

const server = new IpcServer();

// ping：健康检查（Go 侧探活）
server.on('ping', async () => ({ pong: true, version: VERSION }));

// 启动完成 → 通知 Go（runtime.ready）
server.emit('runtime.ready', { version: VERSION });

// 阻塞读 stdin；stdin 关闭（Go 退出）则本进程退出
await server.start();
process.exit(0);
