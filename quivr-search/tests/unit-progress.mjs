import { relative } from "node:path";

export default async function* unitProgress(events) {
  for await (const { type, data } of events) {
    // The spec reporter displays results in test order. Dequeue events arrive
    // when tests begin, even if an earlier file is still running.
    if (type === "test:dequeue") {
      const file = relative(process.cwd(), data.file);
      const test = data.name === data.file ? file : `${file}:${data.line} ${data.name}`;
      yield `[unit] START ${test}\n`;
    } else if (type === "test:complete" && data.name === data.file) {
      yield `[unit] EXIT ${relative(process.cwd(), data.file)}\n`;
    } else if (type === "test:complete" && data.details?.error?.failureType === "testTimeoutFailure") {
      yield `[unit] TIMEOUT ${relative(process.cwd(), data.file)}:${data.line} ${data.name}: ${data.details.error.message}\n`;
    }
  }
}
