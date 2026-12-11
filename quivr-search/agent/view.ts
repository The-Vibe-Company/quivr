// The answer's visual view, on json-render. The model writes it as SpecStream (RFC 6902 JSON Patch
// lines in a ```spec fence of its answer), which json-render's AI SDK transform splits from the
// prose. Those patches never reach a browser: the harness applies them to the model's spec, verifies
// that spec with the catalog's rules (src/lib/viewCatalog.ts), and writes the browser only the patches
// from the last verified spec to the next one, as json-render's own `data-spec` parts. A view shown
// while the answer streams is withdrawn by the same patches when the answer has no cited claim.
import { applySpecStreamPatch, diffToPatches, type Spec } from "@json-render/core";
import { verifySpec, type SpecPatchData, type ViewEvidence } from "../src/lib/viewCatalog.ts";

const EMPTY: Spec = { root: "", elements: {} };
/** Patches of the model's spec that may change it: its root and its elements. Its state never counts. */
const ALLOWED_PATH = /^\/(root|elements(\/[^/]+)?)(\/|$)/u;
/** A bound on what one answer may send: a spec past it is no longer read. */
const MAX_PATCHES = 400;

export class ViewBuilder {
  #raw: Record<string, unknown> = { root: "", elements: {} };
  #shown: Spec = EMPTY;
  #patches = 0;
  readonly #evidence: () => ViewEvidence;
  readonly #write: (data: SpecPatchData) => void;

  /** `evidence` is read on every check, so photos found later count at the end. */
  constructor(evidence: () => ViewEvidence, write: (data: SpecPatchData) => void) {
    this.#evidence = evidence;
    this.#write = write;
  }

  /** The spec the browser has now: verified, and only that. */
  get shown(): Spec {
    return this.#shown;
  }

  /** One patch the model wrote. Applied to its own spec; what the browser sees changes only by what verifies. */
  push(patch: unknown): void {
    if (++this.#patches > MAX_PATCHES) return;
    const p = patch as { op?: unknown; path?: unknown; from?: unknown };
    if (typeof p?.path !== "string" || !ALLOWED_PATH.test(p.path) || (typeof p.from === "string" && !ALLOWED_PATH.test(p.from))) return;
    try {
      applySpecStreamPatch(this.#raw, patch as Parameters<typeof applySpecStreamPatch>[1]);
    } catch {
      return; // A patch that does not apply is the model's mistake; the spec stays as it was.
    }
    this.#show(verifySpec(this.#raw, this.#evidence()));
  }

  /** Re-verifies with the evidence there is now and shows it, or withdraws the view when `keep` is false. */
  publish(keep: boolean): Spec {
    this.#show(keep ? verifySpec(this.#raw, this.#evidence()) : EMPTY);
    return this.#shown;
  }

  #show(next: Spec): void {
    for (const patch of diffToPatches(this.#shown as unknown as Record<string, unknown>, next as unknown as Record<string, unknown>))
      this.#write({ type: "patch", patch: patch as SpecPatchData["patch"] });
    this.#shown = structuredClone(next);
  }
}
