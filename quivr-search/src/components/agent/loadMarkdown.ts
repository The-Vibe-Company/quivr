// The answer renderer's chunk, shared by the turn that draws it and by the
// question box, which warms it while the reader types.
let pending: Promise<typeof import("./MarkdownMessage")> | undefined;
export function loadMarkdown() {
  pending ??= import("./MarkdownMessage").catch((error) => {
    pending = undefined;
    throw error;
  });
  return pending;
}
