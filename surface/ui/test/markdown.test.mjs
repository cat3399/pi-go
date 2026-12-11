import assert from "node:assert/strict";
import test from "node:test";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import ReactMarkdown from "react-markdown";
import {
  markdownRehypePlugins,
  markdownRemarkPlugins,
  normalizeDisplayMath,
} from "../src/markdown.ts";

function renderMarkdown(source) {
  return renderToStaticMarkup(
    React.createElement(
      ReactMarkdown,
      {
        remarkPlugins: markdownRemarkPlugins,
        rehypePlugins: markdownRehypePlugins,
      },
      normalizeDisplayMath(source),
    ),
  );
}

test("single tilde ranges do not render as strikethrough", () => {
  const html = renderMarkdown(
    "- **偶尔发版**（`pi-go` 5~6 分钟、`ijkplayer` 6~8 分钟）：其实很够用。\n- 从 **15~25 分钟 → 3~5 分钟**",
  );
  assert.doesNotMatch(html, /<del>/);
  assert.match(html, /5~6 分钟/);
  assert.match(html, /6~8 分钟/);
  assert.match(html, /<strong>15~25 分钟 → 3~5 分钟<\/strong>/);
});

test("double tilde strikethrough still works including next to CJK punctuation", () => {
  const html = renderMarkdown("保留~~旧方案~~以及一个~~“临时”~~实例");
  assert.match(html, /<del>旧方案<\/del>/);
  assert.match(html, /<del>“临时”<\/del>/);
});

test("CJK bold emphasis works next to Chinese punctuation and characters", () => {
  const html = renderMarkdown(
    "一个**“临时”**实例，**“按需开机”**的模板，**（测试）**方案，**100%**的成功率",
  );
  assert.doesNotMatch(html, /\*\*/);
  assert.match(html, /<strong>“临时”<\/strong>/);
  assert.match(html, /<strong>“按需开机”<\/strong>/);
  assert.match(html, /<strong>（测试）<\/strong>/);
  assert.match(html, /<strong>100%<\/strong>/);
});

test("currency dollar signs do not break bold or trigger math", () => {
  const html = renderMarkdown(
    "你现在有 **2756.48 个计算单元（Compute Units）**，按官方常规价格（100 单元约 $9.99）折算差不多相当于 **$275 左右** 的算力。",
  );
  assert.doesNotMatch(html, /katex/);
  assert.doesNotMatch(html, /\*\*/);
  assert.match(html, /约 \$9\.99）/);
  assert.match(html, /<strong>\$275 左右<\/strong>/);
});

test("LaTeX inline and display math still render via KaTeX", () => {
  const inlineParen = renderMarkdown("结果是 \\(x^2 + y^2\\) 单位");
  assert.match(inlineParen, /katex/);
  assert.doesNotMatch(inlineParen, /katex-display/);

  const inlineDouble = renderMarkdown("公式 $$a + b$$ 和 $$c + d$$");
  assert.match(inlineDouble, /katex/);
  assert.doesNotMatch(inlineDouble, /katex-display/);

  const displayDouble = renderMarkdown("$$x^2 + y^2$$");
  assert.match(displayDouble, /katex-display/);

  const displayBracket = renderMarkdown("\\[x^2 + y^2\\]");
  assert.match(displayBracket, /katex-display/);

  const multiLineBracket = renderMarkdown("\\[\na + b = c\n\\]");
  assert.match(multiLineBracket, /katex-display/);
});

test("code spans and fences are left untouched by math normalization", () => {
  const fenced = normalizeDisplayMath("```tex\n\\(x\\)\n```");
  assert.equal(fenced, "```tex\n\\(x\\)\n```");

  const inlineCode = normalizeDisplayMath("示例 `\\(x\\)` 保持原样");
  assert.equal(inlineCode, "示例 `\\(x\\)` 保持原样");
});
