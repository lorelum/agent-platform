/**
 * 最小 WebSocket 客户端（RFC 6455 子集，零依赖）——S0 spike 专用（issue #63）
 *
 * 为什么不用 Node 原生 WebSocket：app-server 的 capability-token 鉴权要求在
 * 升级请求头带 `Authorization: Bearer <token>`（对照 codex-rs
 * app-server-transport/src/transport/auth.rs），浏览器形态的 WebSocket API
 * 不允许自定义请求头。这里手写握手 + 帧编解码：
 * - 客户端→服务器帧必须掩码（RFC 6455 §5.3），服务器→客户端帧不掩码
 * - 支持文本帧、分片（continuation）、ping→自动 pong、close
 * - 不协商 permessage-deflate（请求头不带扩展，服务器即不会压缩）
 */
import http from 'node:http';
import crypto from 'node:crypto';

const WS_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';

/** 升级被拒（鉴权失败等）——statusCode 保留 HTTP 状态码供场景断言。 */
export class WsUpgradeError extends Error {
  constructor(statusCode, detail) {
    super(`websocket upgrade rejected: HTTP ${statusCode} ${detail}`);
    this.name = 'WsUpgradeError';
    this.statusCode = statusCode;
  }
}

/**
 * 连接 ws://host:port/。token 存在时带 Bearer 头（复刻 worker 的
 * capability-token 鉴权路径）。
 * @returns {Promise<WsConnection>}
 */
export function connectWs({ host = '127.0.0.1', port, token }) {
  return new Promise((resolve, reject) => {
    const key = crypto.randomBytes(16).toString('base64');
    const req = http.request({
      host,
      port,
      path: '/',
      headers: {
        Connection: 'Upgrade',
        Upgrade: 'websocket',
        'Sec-WebSocket-Key': key,
        'Sec-WebSocket-Version': '13',
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
      },
    });
    const timer = setTimeout(() => {
      req.destroy();
      reject(new Error(`connect ws ${host}:${port} timeout`));
    }, 15_000);
    req.on('upgrade', (res, socket, head) => {
      clearTimeout(timer);
      // 校验 Accept（握手正确性自证，失败说明对端不是标准 ws 服务器）
      const expect = crypto.createHash('sha1').update(key + WS_GUID).digest('base64');
      if (res.headers['sec-websocket-accept'] !== expect) {
        socket.destroy();
        reject(new Error('Sec-WebSocket-Accept mismatch'));
        return;
      }
      resolve(new WsConnection(socket, head));
    });
    req.on('response', (res) => {
      // 没有升级 → 鉴权/Origin 策略拒绝（401/403）
      clearTimeout(timer);
      let body = '';
      res.on('data', (c) => (body += c));
      res.on('end', () => reject(new WsUpgradeError(res.statusCode, body.slice(0, 200))));
    });
    req.on('error', (err) => {
      clearTimeout(timer);
      reject(err);
    });
    req.end();
  });
}

export class WsConnection {
  /** @param {import('node:stream').Duplex} socket @param {Buffer} head 升级响应残留字节 */
  constructor(socket, head) {
    this.socket = socket;
    this.buffer = Buffer.from(head);
    /** @type {((text: string) => void) | null} */
    this.onMessage = null;
    /** @type {(() => void) | null} */
    this.onClose = null;
    this.closed = false;
    // 分片累积中的消息
    this.fragOpcode = 0;
    this.fragParts = [];

    socket.setNoDelay(true);
    socket.on('data', (chunk) => this.onData(chunk));
    socket.on('close', () => this.emitClose());
    socket.on('error', () => this.emitClose());
    this.parseFrames();
  }

  emitClose() {
    if (this.closed) return;
    this.closed = true;
    if (this.onClose) this.onClose();
  }

  onData(chunk) {
    this.buffer = Buffer.concat([this.buffer, chunk]);
    this.parseFrames();
  }

  parseFrames() {
    for (;;) {
      const buf = this.buffer;
      if (buf.length < 2) return;
      const fin = (buf[0] & 0x80) !== 0;
      const opcode = buf[0] & 0x0f;
      const masked = (buf[1] & 0x80) !== 0;
      let len = buf[1] & 0x7f;
      let offset = 2;
      if (len === 126) {
        if (buf.length < offset + 2) return;
        len = buf.readUInt16BE(offset);
        offset += 2;
      } else if (len === 127) {
        if (buf.length < offset + 8) return;
        const big = buf.readBigUInt64BE(offset);
        if (big > 2n ** 53n) throw new Error('frame too large');
        len = Number(big);
        offset += 8;
      }
      let mask = null;
      if (masked) {
        if (buf.length < offset + 4) return;
        mask = buf.subarray(offset, offset + 4);
        offset += 4;
      }
      if (buf.length < offset + len) return; // 帧未收全，等更多数据
      let payload = buf.subarray(offset, offset + len);
      if (mask) {
        const out = Buffer.allocUnsafe(len);
        for (let i = 0; i < len; i++) out[i] = payload[i] ^ mask[i & 3];
        payload = out;
      }
      this.buffer = buf.subarray(offset + len);

      switch (opcode) {
        case 0: // continuation
          this.fragParts.push(payload);
          if (fin) this.finishFragment();
          break;
        case 1: // text
        case 2: // binary（协议为 JSON 文本，出现二进制按文本记录）
          if (!fin) {
            this.fragOpcode = opcode;
            this.fragParts = [payload];
          } else {
            this.dispatchMessage(payload.toString('utf8'));
          }
          break;
        case 8: // close：回 close（尽力）后结束
          this.sendFrame(8, Buffer.alloc(0));
          this.socket.end();
          this.emitClose();
          return;
        case 9: // ping → pong（回显载荷）
          this.sendFrame(10, payload);
          break;
        case 10: // pong：忽略
          break;
        default:
          break; // 未知 opcode 丢弃
      }
    }
  }

  finishFragment() {
    const parts = this.fragParts;
    const opcode = this.fragOpcode;
    this.fragOpcode = 0;
    this.fragParts = [];
    if (opcode === 1 || opcode === 2) {
      this.dispatchMessage(Buffer.concat(parts).toString('utf8'));
    }
  }

  dispatchMessage(text) {
    if (this.onMessage) this.onMessage(text);
  }

  send(text) {
    this.sendFrame(1, Buffer.from(text, 'utf8'));
  }

  /** 掩码帧编码并发送（客户端→服务器必须掩码）。 */
  sendFrame(opcode, payload) {
    if (this.closed) return;
    const len = payload.length;
    let header;
    if (len < 126) {
      header = Buffer.allocUnsafe(2);
      header[1] = 0x80 | len;
    } else if (len < 65536) {
      header = Buffer.allocUnsafe(4);
      header[1] = 0x80 | 126;
      header.writeUInt16BE(len, 2);
    } else {
      header = Buffer.allocUnsafe(10);
      header[1] = 0x80 | 127;
      header.writeBigUInt64BE(BigInt(len), 2);
    }
    header[0] = 0x80 | opcode; // FIN=1
    const mask = crypto.randomBytes(4);
    const masked = Buffer.allocUnsafe(len);
    for (let i = 0; i < len; i++) masked[i] = payload[i] ^ mask[i & 3];
    this.socket.write(Buffer.concat([header, mask, masked]));
  }

  /** 优雅关闭：发 close 帧后收尾。 */
  close() {
    if (this.closed) return;
    this.sendFrame(8, Buffer.alloc(0));
    this.socket.end();
    setTimeout(() => this.socket.destroy(), 200).unref();
    this.emitClose();
  }

  /** 突然断开（不发 close 帧）——S5 模拟客户端崩溃。 */
  destroy() {
    this.socket.destroy();
    this.emitClose();
  }
}
