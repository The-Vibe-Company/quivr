// The feed repeats a source many times, so its logo is loaded and rounded once
// per connector. These tests watch that one shared Image serves every tile,
// that tiles join and leave it cleanly, and that a failed logo waits ten
// minutes before another tile may ask again.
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

const { subscribeLogo } = await import("../src/components/feed/SourceLogo.tsx");

let sequence = 0;
const freshId = () => `connector-${++sequence}`;

class FakeImage {
  static all = [];
  constructor() {
    this.src = "";
    this.onload = null;
    this.onerror = null;
    this.naturalWidth = 0;
    this.naturalHeight = 0;
    this.decoding = "";
    FakeImage.all.push(this);
  }
  load(width = 0, height = 0) {
    this.naturalWidth = width;
    this.naturalHeight = height;
    this.onload?.();
  }
  fail() {
    this.onerror?.();
  }
}

const install = () => {
  FakeImage.all = [];
  globalThis.Image = FakeImage;
};

test("every tile of one connector shares a single Image load", () => {
  install();
  const id = freshId();
  let first = 0;
  let second = 0;
  const leaveFirst = subscribeLogo(id, () => (first += 1));
  const leaveSecond = subscribeLogo(id, () => (second += 1));

  assert.equal(FakeImage.all.length, 1);
  assert.equal(
    FakeImage.all[0].src,
    `/demo/sources/logo/${encodeURIComponent(id)}?v=2`,
  );

  FakeImage.all[0].load();
  assert.equal(first, 1);
  assert.equal(second, 1);

  // Settled: a later tile reads the cache without another request.
  let cached = 0;
  const leaveCached = subscribeLogo(id, () => (cached += 1));
  assert.equal(typeof leaveCached, "function");
  assert.equal(FakeImage.all.length, 1);
  leaveCached();
  assert.equal(cached, 0);
  leaveFirst();
  leaveSecond();
});

test("leaving a load removes only that tile's notification", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  install();
  const id = freshId();
  let left = 0;
  let kept = 0;
  const leave = subscribeLogo(id, () => (left += 1));
  subscribeLogo(id, () => (kept += 1));
  leave();
  assert.equal(FakeImage.all.length, 1);

  FakeImage.all[0].fail();
  assert.equal(left, 0);
  assert.equal(kept, 1);
});

test("a failed logo is retried only after ten minutes", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  install();
  const id = freshId();
  let noticed = 0;
  subscribeLogo(id, () => (noticed += 1));
  FakeImage.all[0].fail();
  assert.equal(noticed, 1);
  assert.equal(FakeImage.all.length, 1);

  // Its answer is still remembered: a tile joining now asks nothing new.
  subscribeLogo(id, () => {});
  assert.equal(FakeImage.all.length, 1);

  // Ten minutes on, the remembered miss is dropped and a tile may ask again.
  t.mock.timers.tick(10 * 60 * 1000 - 1);
  subscribeLogo(id, () => {});
  assert.equal(FakeImage.all.length, 1);
  t.mock.timers.tick(1);
  subscribeLogo(id, () => {});
  assert.equal(FakeImage.all.length, 2);
  assert.equal(
    FakeImage.all[1].src,
    `/demo/sources/logo/${encodeURIComponent(id)}?v=2`,
  );
});

test("a canvas that throws while rounding is dropped for the next logo", () => {
  install();
  const made = [];
  let tainted = true;
  const marked = () => {
    const data = new Uint8ClampedArray(64 * 64 * 4);
    for (let y = 16; y < 48; y++)
      for (let x = 16; x < 48; x++) {
        const i = (y * 64 + x) * 4;
        data[i] = data[i + 1] = data[i + 2] = 255;
        data[i + 3] = 255;
      }
    return data;
  };
  const previous = globalThis.document;
  globalThis.document = {
    createElement() {
      const canvas = {
        width: 0,
        height: 0,
        getContext: () => ({
          clearRect() {},
          drawImage() {},
          fillRect() {},
          getImageData: () => {
            if (tainted) throw new Error("tainted canvas");
            return { data: marked() };
          },
          set fillStyle(_value) {},
          set imageSmoothingQuality(_value) {},
        }),
        toDataURL: () => "data:image/png;base64,rounded",
      };
      made.push(canvas);
      return canvas;
    },
  };
  try {
    // A tainted icon makes round() throw: its URL is kept as the fallback and
    // the scratch canvases that touched it are dropped.
    subscribeLogo(freshId(), () => {});
    FakeImage.all.at(-1).load(64, 64);
    assert.equal(made.length, 2);

    // The next icon gets a fresh pair, never the tainted one.
    tainted = false;
    subscribeLogo(freshId(), () => {});
    FakeImage.all.at(-1).load(64, 64);
    assert.equal(made.length, 4);

    // Leave the shared scratch empty for the reuse test that follows.
    tainted = true;
    subscribeLogo(freshId(), () => {});
    FakeImage.all.at(-1).load(64, 64);
  } finally {
    if (previous === undefined) delete globalThis.document;
    else globalThis.document = previous;
  }
});

test("rounding reuses one pair of scratch canvases for every icon", () => {
  install();
  const made = [];
  const previous = globalThis.document;
  globalThis.document = {
    createElement() {
      const canvas = {
        width: 0,
        height: 0,
        getContext: () => ({
          clearRect() {},
          drawImage() {},
          fillRect() {},
          getImageData: () => ({ data: new Uint8ClampedArray(64 * 64 * 4) }),
          set fillStyle(_value) {},
          set imageSmoothingQuality(_value) {},
        }),
        toDataURL: () => "data:image/png;base64,rounded",
      };
      made.push(canvas);
      return canvas;
    },
  };
  try {
    for (const id of [freshId(), freshId()]) {
      subscribeLogo(id, () => {});
      FakeImage.all.at(-1).load(64, 64);
    }
    assert.equal(made.length, 2);
  } finally {
    if (previous === undefined) delete globalThis.document;
    else globalThis.document = previous;
  }
});
