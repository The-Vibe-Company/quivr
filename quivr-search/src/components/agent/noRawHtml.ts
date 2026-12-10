// Stands in for `rehype-raw` in the build (vite.config.ts): the agent's
// answers never render raw HTML, so the HTML parser it would bring (parse5,
// about 55 KB gzip) is left out, and an HTML tag in an answer stays text.
export default function noRawHtml() {
  return undefined;
}
