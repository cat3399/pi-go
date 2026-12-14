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
import {
  dirnameOfPath,
  isFileScheme,
  isFragmentHref,
  markdownUrlTransform,
  resolveLocalFileTarget,
} from "../src/content/markdown-links.ts";

test("resolveLocalFileTarget resolves relative, absolute, and file:// links and images against baseDir", () => {
  assert.equal(resolveLocalFileTarget("README.md", "/root/dev"), "/root/dev/README.md");
  assert.equal(resolveLocalFileTarget("./src/foo.py#L10-L20", "/root/dev"), "/root/dev/src/foo.py");
  assert.equal(resolveLocalFileTarget("../docs/guide.md?tab=1#top", "/root/dev/sub"), "/root/dev/docs/guide.md");
  assert.equal(resolveLocalFileTarget("images/my%20chart.png", "/root/dev"), "/root/dev/images/my chart.png");
  assert.equal(resolveLocalFileTarget("100%_done.png", "/root/dev"), "/root/dev/100%_done.png");
  assert.equal(resolveLocalFileTarget("/tmp/plot.png?v=1", "/root/dev"), "/tmp/plot.png");
  assert.equal(resolveLocalFileTarget("file:///root/dev/notes.md#L10-L20"), "/root/dev/notes.md");
  assert.equal(resolveLocalFileTarget("file://localhost/tmp/a%20b.png"), "/tmp/a b.png");
  assert.equal(resolveLocalFileTarget("file:///C:/Users/me/my%20doc.md#L5"), "C:/Users/me/my doc.md");
  assert.equal(resolveLocalFileTarget("C:\\Users\\me\\a.md#L2"), "C:/Users/me/a.md");
  assert.equal(resolveLocalFileTarget("..\\docs\\a.md", "C:\\Users\\me\\proj"), "C:/Users/me/docs/a.md");
});

test("resolveLocalFileTarget leaves external URLs, fragments, remote file hosts, and unsafe schemes untouched", () => {
  assert.equal(resolveLocalFileTarget("#section-1", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("https://example.com/a.md", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("//cdn.example.com/a.png", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("mailto:test@example.com", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("javascript:alert(1)", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("data:image/png;base64,AAA", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("vscode://file/root/dev/a.md", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("file://remote-host/share/a.md", "/root/dev"), null);
  assert.equal(resolveLocalFileTarget("relative.md", ""), null);
  assert.equal(isFragmentHref("#heading"), true);
  assert.equal(isFileScheme("file:///tmp/a.png"), true);
  assert.equal(isFileScheme("https://example.com"), false);
});

test("dirnameOfPath handles POSIX and Windows file paths", () => {
  assert.equal(dirnameOfPath("/root/dev/docs/guide.md"), "/root/dev/docs");
  assert.equal(dirnameOfPath("/guide.md"), "/");
  assert.equal(dirnameOfPath("C:\\Users\\me\\docs\\guide.md"), "C:/Users/me/docs");
  assert.equal(dirnameOfPath("C:\\guide.md"), "C:/");
  assert.equal(dirnameOfPath(""), "");
});

test("markdownUrlTransform preserves safe external, relative, and file:// URLs while blocking unsafe schemes", () => {
  assert.equal(markdownUrlTransform("https://example.com/a"), "https://example.com/a");
  assert.equal(markdownUrlTransform("./images/plot.png"), "./images/plot.png");
  assert.equal(markdownUrlTransform("file:///root/dev/notes.md#L10-L20"), "file:///root/dev/notes.md#L10-L20");
  assert.equal(markdownUrlTransform("#toc"), "#toc");
  assert.equal(markdownUrlTransform("javascript:alert(1)"), "");
  assert.equal(markdownUrlTransform("data:text/html,<script>alert(1)</script>"), "");
});

test("ReactMarkdown sanitize + urlTransform pipeline passes relative and file:// targets to components while blocking javascript:", () => {
  const seenLinks = [];
  const seenImages = [];
  renderToStaticMarkup(
    React.createElement(
      ReactMarkdown,
      {
        remarkPlugins: markdownRemarkPlugins,
        rehypePlugins: markdownRehypePlugins,
        urlTransform: markdownUrlTransform,
        components: {
          a({ href, children }) {
            seenLinks.push(href ?? "");
            return React.createElement("a", { href }, children);
          },
          img({ src, alt }) {
            seenImages.push(src ?? "");
            return React.createElement("img", { src, alt });
          },
        },
      },
      normalizeDisplayMath([
        "[rel](./docs/a.md#L1-L5)",
        "[file](file:///root/dev/notes.md#L10-L20)",
        "[xss](javascript:alert(1))",
        "![rel-img](./assets/plot.png)",
        "![file-img](file:///tmp/chart.png)",
        "![bad-img](javascript:alert(1))",
      ].join("\n\n")),
    ),
  );
  assert.deepEqual(seenLinks, [
    "./docs/a.md#L1-L5",
    "file:///root/dev/notes.md#L10-L20",
    "",
  ]);
  assert.deepEqual(seenImages, [
    "./assets/plot.png",
    "file:///tmp/chart.png",
    "",
  ]);
});
