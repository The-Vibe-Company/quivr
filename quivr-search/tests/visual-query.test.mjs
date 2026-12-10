import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// The hook is tested with a tiny React runtime: production code is untouched,
// and the fake only supplies the hooks' persistence between renders.
const reactSource = `
const slots = [];
let cursor = 0;
let scheduler = null;
let afterRender = [];
const changed = (a, b) => !a || !b || a.length !== b.length || a.some((v, i) => !Object.is(v, b[i]));
function slot() {
  while (cursor >= slots.length) slots.push({});
  return slots[cursor++];
}
function schedule() {
  if (scheduler) scheduler();
}
export function __setScheduler(fn) { scheduler = fn; }
export function __reset() { slots.length = 0; cursor = 0; afterRender = []; }
export function __begin() { cursor = 0; afterRender = []; }
export function __end() {
  const effects = afterRender;
  afterRender = [];
  for (const s of effects) {
    if (s.cleanup) s.cleanup();
    s.cleanup = s.fn();
  }
}
export function __unmount() {
  for (const s of slots) {
    if (s.cleanup) s.cleanup();
    s.cleanup = null;
  }
}
export function useState(initial) {
  const s = slot();
  if (!("value" in s)) s.value = typeof initial === "function" ? initial() : initial;
  const set = (next) => {
    const value = typeof next === "function" ? next(s.value) : next;
    if (Object.is(value, s.value)) return;
    s.value = value;
    schedule();
  };
  return [s.value, set];
}
export function useRef(initial) {
  const s = slot();
  if (!("ref" in s)) s.ref = { current: initial };
  return s.ref;
}
export function useCallback(fn, deps) {
  const s = slot();
  if (!("value" in s) || changed(s.deps, deps)) {
    s.value = fn;
    s.deps = deps;
  }
  return s.value;
}
export function useMemo(fn, deps) {
  const s = slot();
  if (!("value" in s) || changed(s.deps, deps)) {
    s.value = fn();
    s.deps = deps;
  }
  return s.value;
}
export function useEffect(fn, deps) {
  const s = slot();
  if (!("deps" in s) || changed(s.deps, deps)) {
    s.deps = deps;
    s.fn = fn;
    afterRender.push(s);
  }
}
`;
const reactUrl = "data:text/javascript;base64," + Buffer.from(reactSource).toString("base64");
const loader = `
export async function resolve(specifier, context, nextResolve) {
  if (specifier === "react")
    return { url: ${JSON.stringify(reactUrl)}, format: "module", shortCircuit: true };
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]s$/.test(specifier)) {
    try { return await nextResolve(specifier + ".ts", context); } catch {}
  }
  return nextResolve(specifier, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));

const react = await import(reactUrl);
const { useVisualQuery } = await import("../src/components/images/useVisualQuery.ts");

const flush = () => new Promise((done) => setTimeout(done, 0));

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function jsonResponse(body, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: { get: () => "application/json" },
    json: async () => body,
  };
}

function harness() {
  react.__reset();
  let props;
  let latest;
  let scheduled = false;
  const render = (next) => {
    props = next;
    react.__begin();
    latest = useVisualQuery(props);
    react.__end();
    return latest;
  };
  react.__setScheduler(() => {
    if (scheduled) return;
    scheduled = true;
    queueMicrotask(() => {
      scheduled = false;
      render(props);
    });
  });

  const fetches = [];
  const reads = [];
  globalThis.fetch = (url, options) => {
    const waiting = deferred();
    const call = {
      url,
      options,
      respond(body, status = 200) {
        waiting.resolve(jsonResponse(body, status));
      },
      fail(error) {
        waiting.reject(error);
      },
    };
    fetches.push(call);
    return waiting.promise;
  };
  globalThis.FileReader = class {
    constructor() {
      this.result = null;
      this.onload = null;
      this.onerror = null;
      this.onabort = null;
      this.aborted = false;
      reads.push(this);
    }
    readAsDataURL(file) {
      this.file = file;
      const reader = this;
      this.read = {
        file,
        finish(value) {
          reader.result = value;
          reader.onload?.();
        },
        fail() {
          reader.onerror?.();
        },
      };
    }
    abort() {
      if (this.aborted) return;
      this.aborted = true;
      this.onabort?.();
    }
  };

  return {
    render,
    get latest() {
      return latest;
    },
    fetches,
    reads,
    file(name = "harbor.png", type = "image/png") {
      return new File([new Uint8Array([1, 2, 3])], name, { type });
    },
  };
}

const baseProps = (overrides = {}) => ({
  corpus: "photos",
  onStart() {},
  onUnauthorized() {},
  ...overrides,
});

test("the upload and the data-URL preview start together and merge in either order", async () => {
  const h = harness();
  const originalCreate = URL.createObjectURL;
  URL.createObjectURL = () => {
    throw new Error("blob: URLs are forbidden by the strict image CSP");
  };
  try {
    h.render(baseProps());
    const file = h.file();

    const search = h.latest.searchFile(file);
    // Both the network upload and the FileReader read are already pending:
    // the preview no longer sits between validation and the upload.
    assert.equal(h.reads.length, 1);
    assert.equal(h.fetches.length, 1);
    assert.equal(h.reads[0].file, file);
    assert.equal(h.fetches[0].options.body, file);
    assert.match(h.fetches[0].url, /mode=query/);
    assert.match(h.fetches[0].url, /corpus_id=photos/);

    // Upload first: the blob id lands while the preview is still read.
    h.fetches[0].respond({ blob_id: "blob_1", media_type: "image/png", size_bytes: 3, sha256: "abc" });
    await flush();
    assert.deepEqual(h.latest.visual, { blobId: "blob_1", label: "harbor.png", previewSrc: "", kind: "upload" });
    assert.equal(h.latest.uploading, false);

    h.reads[0].read.finish("data:image/png;base64,AAAA");
    await flush();
    assert.deepEqual(h.latest.visual, {
      blobId: "blob_1",
      label: "harbor.png",
      previewSrc: "data:image/png;base64,AAAA",
      kind: "upload",
    });

    // Preview first: the preview shows while the upload is still in flight.
    const second = h.file("sunset.png");
    const secondSearch = h.latest.searchFile(second);
    assert.equal(h.reads.length, 2);
    assert.equal(h.fetches.length, 2);
    h.reads[1].read.finish("data:image/png;base64,BBBB");
    await flush();
    assert.deepEqual(h.latest.visual, {
      blobId: "",
      label: "sunset.png",
      previewSrc: "data:image/png;base64,BBBB",
      kind: "upload",
    });
    assert.equal(h.latest.uploading, true);

    h.fetches[1].respond({ blob_id: "blob_2", media_type: "image/png", size_bytes: 3, sha256: "def" });
    await flush();
    assert.deepEqual(h.latest.visual, {
      blobId: "blob_2",
      label: "sunset.png",
      previewSrc: "data:image/png;base64,BBBB",
      kind: "upload",
    });
    assert.equal(h.latest.uploading, false);
    await Promise.all([search, secondSearch]);
  } finally {
    URL.createObjectURL = originalCreate;
  }
});

test("a superseded file never clobbers the image chosen next", async () => {
  const h = harness();
  h.render(baseProps());

  const first = h.file("first.png");
  const firstSearch = h.latest.searchFile(first);
  const second = h.file("second.png");
  const secondSearch = h.latest.searchFile(second);
  assert.equal(h.reads.length, 2);
  assert.equal(h.fetches.length, 2);
  assert.equal(h.reads[0].aborted, true, "the first preview read is cancelled");

  // The first file's promises settle only after the second was chosen.
  h.reads[0].read.finish("data:image/png;base64,FIRST");
  h.fetches[0].respond({ blob_id: "blob_first", media_type: "image/png", size_bytes: 3, sha256: "1" });
  await flush();
  assert.equal(h.latest.visual, null);
  assert.equal(h.latest.uploading, true);

  h.reads[1].read.finish("data:image/png;base64,SECOND");
  h.fetches[1].respond({ blob_id: "blob_second", media_type: "image/png", size_bytes: 3, sha256: "2" });
  await flush();
  assert.deepEqual(h.latest.visual, {
    blobId: "blob_second",
    label: "second.png",
    previewSrc: "data:image/png;base64,SECOND",
    kind: "upload",
  });
  assert.equal(h.latest.uploading, false);
  await Promise.all([firstSearch, secondSearch]);
});

test("a failed upload clears the image once, and a late preview cannot resurrect it", async () => {
  const h = harness();
  h.render(baseProps());

  const search = h.latest.searchFile(h.file());
  h.fetches[0].respond({ message: "L’envoi a échoué." }, 500);
  await flush();
  assert.equal(h.latest.visual, null);
  assert.equal(h.latest.error, "L’envoi a échoué.");
  assert.equal(h.latest.uploading, false);

  h.reads[0].read.finish("data:image/png;base64,LATE");
  await flush();
  assert.equal(h.latest.visual, null, "the late preview must not restore a failed image");
  assert.equal(h.latest.error, "L’envoi a échoué.");
  await search;
});

test("401 stops the search without showing an upload error", async () => {
  const h = harness();
  let unauthorized = 0;
  h.render(baseProps({ onUnauthorized: () => (unauthorized += 1) }));

  const search = h.latest.searchFile(h.file());
  h.reads[0].read.finish("data:image/png;base64,AAAA");
  await flush();
  h.fetches[0].respond({ message: "session expirée" }, 401);
  await flush();

  assert.equal(unauthorized, 1);
  assert.equal(h.latest.error, "");
  assert.equal(h.latest.uploading, false);
  assert.equal(h.latest.visual.previewSrc, "data:image/png;base64,AAAA");
  await search;
});

test("drop and dismissError keep their identities across renders", async () => {
  const h = harness();
  const props = baseProps();
  h.render(props);
  const drop = h.latest.drop;
  const dismissError = h.latest.dismissError;

  h.render(props);
  assert.equal(h.latest.drop, drop);
  assert.equal(h.latest.dismissError, dismissError);

  h.render(baseProps({ disabled: true }));
  assert.notEqual(h.latest.drop, drop, "a different disabled state gets its own drop handlers");
  assert.equal(h.latest.dismissError, dismissError);

  h.latest.dismissError();
  await flush();
});
