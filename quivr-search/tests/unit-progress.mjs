import { relative } from "node:path";

export default async function* unitProgress(events) {
  for await (const { type, data } of events) {
    if (type !== "test:dequeue" && type !== "test:complete") continue;

    const file = relative(process.cwd(), data.file);
    const isFile = data.name === data.file || data.name === file;
    const test = isFile ? file : `${file}:${data.line} ${data.name}`;
    // The spec reporter displays results in test order. Dequeue events arrive
    // when tests begin, even if an earlier file is still running.
    if (type === "test:dequeue") {
      yield `[unit] START ${test}\n`;
    } else if (isFile) {
      yield `[unit] EXIT ${test}\n`;
    } else if (data.details?.error?.failureType === "testTimeoutFailure") {
      yield `[unit] TIMEOUT ${test}: ${data.details.error.message}\n`;
    }
  }
}
