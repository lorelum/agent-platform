import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

// Pinned OMP normally scans even fenced source for @files. Keep source out of
// command/mention processing and insert it only into the actual user message.
const root = join(process.argv[2], 'node_modules/@oh-my-pi/pi-coding-agent/src');
function adapt(file, replacements) {
  const path = join(root, file);
  let source = readFileSync(path, 'utf8');
  for (const [before, after, expected = 1] of replacements) {
    if (source.split(before).length !== expected + 1) throw new Error(`Pinned OMP literal prompt shape changed: ${file}: ${before}`);
    source = source.replaceAll(before, () => after);
  }
  writeFileSync(path, source);
}

adapt('modes/rpc/rpc-mode.ts', [
  ['const receiveFrame = (parsed: unknown): void => {', `const receiveFrame = (parsed: unknown): void => {
    if (isRecord(parsed) && (parsed.type === 'ap_literal_prompt' || parsed.type === 'ap_literal_steer')) {
      if (typeof parsed.message !== 'string') { output(error(typeof parsed.id === 'string' ? parsed.id : undefined, 'parse', 'Expected source text')); return; }
      parsed = { ...parsed, type: parsed.type === 'ap_literal_prompt' ? 'prompt' : 'steer', apLiteralText: parsed.message, message: 'Attached source document' };
    }`],
  ['let text = command.message;\n\t\t\tlet images', `const literal = 'apLiteralText' in command && typeof command.apLiteralText === 'string' ? { apLiteralText: command.apLiteralText } : undefined;
      let text = command.message;
      let images`],
  ['if (runner?.hasHandlers("input"))', 'if (!literal && runner?.hasHandlers("input"))'],
  ['await session.steer(text, images);', 'await session.steer(text, images, { ...literal });'],
  ['session.prompt(text, {\n\t\t\t\t\t\t\t\timages,', 'session.prompt(text, {\n                                ...literal, images,'],
]);
adapt('session/agent-session.ts', [
  ['const typedText = options?.typedText ?? text;', `const documentText = options && 'apLiteralText' in options && typeof options.apLiteralText === 'string' ? options.apLiteralText : undefined;
    const typedText = documentText ?? options?.typedText ?? text;`],
  ['this.#queueUserMessage(expandedText, options?.images, streamingBehavior, {', 'this.#queueUserMessage(documentText ?? expandedText, options?.images, streamingBehavior, { ...options,'],
  ['this.#queueUserMessage(expandedText, imagesWithKeptVideos, streamingBehavior, {', 'this.#queueUserMessage(documentText ?? expandedText, imagesWithKeptVideos, streamingBehavior, { ...options,'],
  ['{ type: "text", text: options?.synthetic ? expandedText : input.display },', '{ type: "text", text: documentText ?? (options?.synthetic ? expandedText : input.display) },'],
  ['const preparing = this.#queueUserMessage(expanded.text, images, "steer", {', `const literal = options && 'apLiteralText' in options && typeof options.apLiteralText === 'string' ? options.apLiteralText : undefined;
    const preparing = this.#queueUserMessage(literal ?? expanded.text, images, "steer", { ...options,`],
  ['const raw = options?.rawText ?? text;\n\t\tconst rawText = this.#providerBoundary.obfuscateText(raw) ?? raw;', `const literal = options && 'apLiteralText' in options && typeof options.apLiteralText === 'string';
    const raw = options?.rawText ?? text;
    const rawText = literal ? text : this.#providerBoundary.obfuscateText(raw) ?? raw;`],
  ['const input =\n\t\t\toptions?.preparedInput ??\n\t\t\t(await this.#prepareUserInput(text, options?.richText, attribution === "user", {\n\t\t\t\timages,\n\t\t\t\taudios: options?.audios,\n\t\t\t}));', `const input = literal
      ? { richText: undefined, display: text, imageRefs: undefined, audioRefs: undefined, model: text }
      : options?.preparedInput ??
        (await this.#prepareUserInput(text, options?.richText, attribution === "user", {
          images,
          audios: options?.audios,
        }));`],
  ['const content: UserContentBlock[] = [{ type: "text", text: input.display }];', `const content: UserContentBlock[] = [{ type: "text", text: input.display, ...(literal ? { apDocument: true } : {}) }];`],
]);
adapt('session/messages.ts', [
  // The template renderer normalizes trailing whitespace. Render the notice
  // before inserting literal content; preserve normal steering behavior.
  ['text: renderSteeringEnvelope(text) }]', `text: message.content.some(part => 'apDocument' in part && part.apDocument === true)
    ? renderSteeringEnvelope('AP_DOCUMENT_SLOT').replace('AP_DOCUMENT_SLOT', () => text)
    : renderSteeringEnvelope(text) }]`],
]);
