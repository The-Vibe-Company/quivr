// AddText keeps the draft save cheap: byte counting allocates nothing, writes
// coalesce without losing the last keystroke, and receipt polling stays still
// while the tab is hidden.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// Node strips types from .ts but not JSX; source components import their
// siblings without extensions, as Vite resolves them. Transform .tsx with the
// same Oxc transform Vite's rolldown build uses, and try the .ts(x) extension.
const transform = import.meta.resolve("rolldown/utils");
const loader = `
import { transformSync } from ${JSON.stringify(transform)};
import { readFileSync } from "node:fs";
export async function resolve(specifier, context, nextResolve) {
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]sx?$/.test(specifier)) {
    for (const extension of [".ts", ".tsx"]) {
      try { return await nextResolve(specifier + extension, context); } catch {}
    }
  }
  return nextResolve(specifier, context);
}
export async function load(url, context, nextLoad) {
  if (url.endsWith(".tsx")) {
    const result = transformSync(new URL(url).pathname, readFileSync(new URL(url), "utf8"), {
      jsx: { runtime: "automatic" },
      lang: "tsx",
    });
    if (result.errors?.length) throw new Error(result.errors.map((error) => error.message).join("\\n"));
    return { format: "module", source: result.code, shortCircuit: true };
  }
  return nextLoad(url, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));

const { createDraftWriter, DRAFT_SAVE_MS, pollWhileVisible, RECEIPT_POLL_MS, utf8ByteLength } =
  await import("../src/components/AddText.tsx");

const encoder = new TextEncoder();
const sampleTexts = [
  "",
  "plain ascii",
  "éàüñç",
  "Crème brûlée",
  "日本語のテキスト",
  "emoji 😀🚀🧑🏽‍💻",
  "e\u0301 combining",
  "\u0000\u007f\u0080\u07ff\u0800\uffff",
  "\u{10000}\u{1f600}\u{10ffff}",
  "\ud83d\ude00",
  "\ud800",
  "\udfff",
  "a\ud800b",
  "a\udfffb",
  "\ud800\ud800",
  "\udc00\udc00",
  "\udc00\ud800",
  "\ud800\udc00\udc00",
  "\ud800\ud83d\ude00",
];

test("the byte length matches TextEncoder on ASCII, accents, emoji and lone surrogates", () => {
  for (const text of sampleTexts) {
    assert.equal(utf8ByteLength(text), encoder.encode(text).length, JSON.stringify(text));
  }
});

test("UTF-8 length changes at 1, 2, 3 and 4 byte boundaries", () => {
  const cases = [
    [0x7f, 1],
    [0x80, 2],
    [0x7ff, 2],
    [0x800, 3],
    [0xffff, 3],
    [0x10000, 4],
    [0x10ffff, 4],
  ];
  for (const [codePoint, bytes] of cases) {
    assert.equal(utf8ByteLength(String.fromCodePoint(codePoint)), bytes, `U+${codePoint.toString(16)}`);
  }
});

test("a lone surrogate is the three-byte replacement character, as TextEncoder writes it", () => {
  assert.equal(utf8ByteLength("\ud800"), 3);
  assert.equal(utf8ByteLength("\udfff"), 3);
  assert.equal(utf8ByteLength("a\ud800b"), 5);
  assert.equal(utf8ByteLength("\ud800\udc00"), 4, "a valid pair is one four-byte code point");
});

test("counting length never constructs a TextEncoder", () => {
  const Real = globalThis.TextEncoder;
  globalThis.TextEncoder = class {
    constructor() {
      throw new Error("a TextEncoder was allocated");
    }
  };
  try {
    assert.equal(utf8ByteLength("é😀"), 6);
  } finally {
    globalThis.TextEncoder = Real;
  }
});

test("rapid draft snapshots coalesce into one write, and flush writes the latest at once", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  assert.equal(DRAFT_SAVE_MS, 300);
  const writes = [];
  const writer = createDraftWriter((value) => writes.push(value));

  writer.write("a");
  t.mock.timers.tick(100);
  writer.write("ab");
  t.mock.timers.tick(299);
  assert.deepEqual(writes, []);
  t.mock.timers.tick(1);
  assert.deepEqual(writes, ["ab"]);

  writer.write("abc");
  writer.flush();
  assert.deepEqual(writes, ["ab", "abc"], "submit persistence does not wait for the delay");
  t.mock.timers.tick(1000);
  assert.deepEqual(writes, ["ab", "abc"], "the flushed timer is cancelled");
  writer.flush();
  assert.deepEqual(writes, ["ab", "abc"], "a flush with no pending write writes nothing");
});

function visibility(initial = "visible") {
  const listeners = new Set();
  return {
    visibilityState: initial,
    added: 0,
    removed: 0,
    addEventListener(type, listener) {
      assert.equal(type, "visibilitychange");
      this.added += 1;
      listeners.add(listener);
    },
    removeEventListener(type, listener) {
      assert.equal(type, "visibilitychange");
      this.removed += 1;
      listeners.delete(listener);
    },
    change(state) {
      this.visibilityState = state;
      for (const listener of [...listeners]) listener();
    },
    get listeners() {
      return listeners.size;
    },
  };
}

async function settle() {
  for (let i = 0; i < 5; i += 1) await Promise.resolve();
}

test("receipt polling answers immediately, waits after each answer, and wakes a hidden tab once", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  assert.equal(RECEIPT_POLL_MS, 700);
  const source = visibility();
  let polls = 0;
  const stop = pollWhileVisible(() => {
    polls += 1;
  }, RECEIPT_POLL_MS, source);

  assert.equal(source.listeners, 1);
  t.mock.timers.tick(0);
  await settle();
  assert.equal(polls, 1);

  t.mock.timers.tick(699);
  await settle();
  assert.equal(polls, 1);
  t.mock.timers.tick(1);
  await settle();
  assert.equal(polls, 2);

  source.change("hidden");
  t.mock.timers.tick(10000);
  await settle();
  assert.equal(polls, 2, "a hidden tab fetches nothing");

  source.change("visible");
  t.mock.timers.tick(0);
  await settle();
  assert.equal(polls, 3, "showing the page refreshes once");
  t.mock.timers.tick(700);
  await settle();
  assert.equal(polls, 4);

  stop();
  assert.equal(source.listeners, 0);
  assert.equal(source.added, 1);
  assert.equal(source.removed, 1);
  t.mock.timers.tick(10000);
  await settle();
  assert.equal(polls, 4, "teardown clears the timer");
});

test("a page already hidden waits for visibility before its first poll", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const source = visibility("hidden");
  let polls = 0;
  const stop = pollWhileVisible(() => {
    polls += 1;
  }, 700, source);

  t.mock.timers.tick(10000);
  await settle();
  assert.equal(polls, 0);

  source.change("visible");
  t.mock.timers.tick(0);
  await settle();
  assert.equal(polls, 1);
  t.mock.timers.tick(700);
  await settle();
  assert.equal(polls, 2);

  stop();
  assert.equal(source.listeners, 0);
});

test("a slow answer delays the next poll instead of overlapping it", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  let polls = 0;
  let release = () => {};
  const stop = pollWhileVisible(
    () => {
      polls += 1;
      return new Promise((resolve) => {
        release = resolve;
      });
    },
    700,
    null,
  );

  t.mock.timers.tick(0);
  await settle();
  assert.equal(polls, 1);
  t.mock.timers.tick(10000);
  await settle();
  assert.equal(polls, 1, "no second request while the first is in flight");

  release();
  await settle();
  t.mock.timers.tick(699);
  await settle();
  assert.equal(polls, 1);
  t.mock.timers.tick(1);
  await settle();
  assert.equal(polls, 2, "the delay starts after the answer arrives");

  stop();
});

test("polling works without a document and still tears down", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const realDocument = globalThis.document;
  delete globalThis.document;
  try {
    let polls = 0;
    const stop = pollWhileVisible(() => {
      polls += 1;
    }, 700);
    t.mock.timers.tick(0);
    await settle();
    assert.equal(polls, 1);
    t.mock.timers.tick(700);
    await settle();
    assert.equal(polls, 2);

    stop();
    t.mock.timers.tick(7000);
    await settle();
    assert.equal(polls, 2);
  } finally {
    if (realDocument !== undefined) globalThis.document = realDocument;
  }
});
