// Answer facts keyed to frozen case/turn IDs. These are checked against the
// answer text, never the citations or model-provided evidence.
const facts = {
  "d04/1": [/\bcopper\b/i], "d05/1": [/\bglass\b/i], "d06/1": [/\b2024\b/],
  "d07/1": [/\b(?:17|seventeen)\s+posts\b/i],
  "d08/1": [/\bcedar\s+yard\b/i], "d09/1": [/\bglass\b/i, /\b(?:excluded|omitted|left out|filtered out)\b/i],
  "d12/1": [/\b(?:reports?|reported|indirect)\b/i, /\bbefore\s+noon\b/i],
  "d13/1": [/\b(?:givre|glace|ice|frost)\b/i, /(?:\bc[âa]ble\b)/i],
  "d14/1": [/\b(?:8|eight)\s*(?:degrees?\s+(?:celsius|centigrade)|°\s*c\b)/i, /\bpebble\s+annex\b/i],
  "d17/1": [/\bceramic\b/i], "d18/1": [/\bglass\b/i],
  "d20/1": [/\bcopper\b/i], "d20/2": [/\bstone\b/i],
  "h03/1": [/\bclay\s+jars\b/i], "h04/1": [/\bwooden\s+crates\b/i],
  "h05/1": [/\b(?:6|six)[\s-]*(?:mm|millimet(?:er|re)s?)\b/i],
  "h07/1": [/\bwooden\s+crates\b/i, /\b(?:excluded|omitted|left out|filtered out)\b/i],
  "h09/1": [/\b(?:reported speech|indirect speech|not a direct quote)\b/i],
  "h10/1": [/\b(?:place|square)\b/i, /\b(?:inond\p{L}*|flood\p{L}*)\b/iu],
  "h11/1": [/\b(?:40|forty)\s*(?:%|percent\b)/i, /\bslate\s+cabinet\b/i],
  "h13/1": [/\bbrass\b/i, /\bpendulum\b/i],
  "h15/1": [/\bclay\s+jars\b/i], "h15/2": [/\blinen\s+sacks\b/i],
};
const literal = new Set(["d01/1", "d02/1", "d03/1", "d10/1", "d19/1", "h01/1", "h02/1", "h08/1", "h14/1"]);

export function answerOracle(caseId, index, turn) {
  const id = `${caseId}/${index + 1}`;
  if (turn.abstain) return null;
  const verbatim = turn.verbatim ?? (literal.has(id) ? [turn.answer] : []);
  const required = facts[id] ?? [];
  if (!verbatim.length && !required.length) throw new Error("Missing independent answer expectation");
  return (answer) => {
    const visible = answer.replace(/\[\d+\]/g, "").replace(/[*_]/g, "");
    if (!verbatim.every((text) => visible.includes(text)) || !required.every((fact) => fact.test(visible))) return false;
    if (id !== "d14/1") return true;
    // A correct number elsewhere in a contradictory answer is insufficient.
    const celsius = /(?:[-−]\s*)?(?:\d+(?:[.,]\d+)?|[a-z]+)\s*(?:degrees?\s+(?:celsius|centigrade)|°\s*c\b)/gi;
    return [...visible.matchAll(celsius)].every(([reading]) => /^(?:8|eight)(?=\s|°)/i.test(reading));
  };
}

// Align the authored transcription fixture in source order, before any
// engine response is read. Repeated utterances are distinct timed spans.
export function authoredPlayback(fixture) {
  let cursor = 0;
  return fixture.response.segments.map(({ text, start, end }) => {
    const index = fixture.transcript.indexOf(text, cursor);
    if (index < 0) throw new Error("Authored audio segment is absent");
    cursor = index + text.length;
    return {
      start_rune: [...fixture.transcript.slice(0, index)].length,
      end_rune: [...fixture.transcript.slice(0, cursor)].length,
      start_ms: Math.round(start * 1000),
      end_ms: Math.round(end * 1000),
    };
  });
}
