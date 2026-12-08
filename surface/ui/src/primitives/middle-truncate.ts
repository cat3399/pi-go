function charWeight(ch: string): number {
  const code = ch.codePointAt(0) ?? 0;
  return code > 0x7f ? 2 : 1;
}

function visualWeight(chars: string[]): number {
  let total = 0;
  for (const ch of chars) total += charWeight(ch);
  return total;
}

// Split a filename or path into [head, tail] for CSS middle truncation so
// trailing distinguishing characters and file extensions stay visible.
export function splitMiddleTruncate(value: string): [string, string] {
  if (!value) return ["", ""];
  const chars = Array.from(value);
  const totalWeight = visualWeight(chars);
  if (totalWeight <= 14) return [value, ""];

  // Reserve up to ~12 visual units for the tail, capped so the head always keeps
  // meaningful leading context even inside narrow sidebars or mobile tabs.
  const maxTailWeight = Math.min(12, Math.floor(totalWeight * 0.45));
  if (maxTailWeight < 4) return [value, ""];

  // Detect an optional extension (and optional :line-range suffix on tool paths)
  // in the final path segment so we avoid breaking mid-extension when possible.
  const lastSlash = Math.max(value.lastIndexOf("/"), value.lastIndexOf("\\"));
  const base = lastSlash >= 0 ? value.slice(lastSlash + 1) : value;
  const lineMatch = base.match(/:\d+(?:[\u2013-]\d+)?$/);
  const lineSuffix = lineMatch ? lineMatch[0] : "";
  const baseWithoutLines = lineSuffix ? base.slice(0, -lineSuffix.length) : base;
  const dot = baseWithoutLines.lastIndexOf(".");
  const ext = dot > 0 && baseWithoutLines.length - dot <= 10 ? baseWithoutLines.slice(dot) : "";
  const anchorTail = ext + lineSuffix;
  const anchorChars = Array.from(anchorTail);
  const anchorWeight = visualWeight(anchorChars);

  let tailCount = 0;
  let tailWeight = 0;
  if (anchorCountFits(anchorChars.length, chars.length, anchorWeight, maxTailWeight)) {
    tailCount = anchorChars.length;
    tailWeight = anchorWeight;
  }

  for (let i = chars.length - 1 - tailCount; i >= 1; i -= 1) {
    const nextWeight = tailWeight + charWeight(chars[i]!);
    if (nextWeight > maxTailWeight) break;
    // Leave at least 4 visual units in head so the leading portion is readable.
    if (totalWeight - nextWeight < 4) break;
    tailWeight = nextWeight;
    tailCount += 1;
  }

  if (tailCount <= 0 || tailCount >= chars.length) return [value, ""];
  return [chars.slice(0, chars.length - tailCount).join(""), chars.slice(chars.length - tailCount).join("")];
}

function anchorCountFits(anchorLen: number, totalLen: number, anchorWeight: number, maxTailWeight: number): boolean {
  return anchorLen > 0 && anchorLen < totalLen && anchorWeight <= maxTailWeight;
}
