import {
  createContext,
  memo,
  type ImgHTMLAttributes,
  type MouseEvent,
  useContext,
  useEffect,
  useMemo,
  useState,
} from "react";
import { Check, Copy } from "lucide-react";
import ReactMarkdown, { type Components } from "react-markdown";
import "katex/dist/katex.min.css";
import {
  markdownRehypePlugins,
  markdownRemarkPlugins,
  normalizeDisplayMath,
} from "../markdown";
import { ImagePreview } from "../primitives/ImagePreview";
import {
  isFileScheme,
  isFragmentHref,
  markdownUrlTransform,
  resolveLocalFileTarget,
} from "./markdown-links";

export interface MarkdownMediaContextValue {
  baseDir?: string;
  onPreviewFile?(path: string): void;
  peekLocalImage?(path: string): string | null;
  resolveLocalImage?(path: string): Promise<string | null>;
}

export const MarkdownMediaContext = createContext<MarkdownMediaContextValue | null>(null);

interface MarkdownBodyProps {
  children: string;
  isStreaming?: boolean;
  loadImages?: boolean;
}

function CodeBlock({ code, language }: { code: string; language: string }) {
  const [copied, setCopied] = useState(false);

  const copy = async () => {
    await navigator.clipboard.writeText(code);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1500);
  };

  return (
    <div className="pi-markdown-code">
      <div className="pi-markdown-code-header">
        <span>{language === "bash" ? "Bash" : language === "shell" ? "Shell" : language === "text" || !language ? "纯文本" : language}</span>
        <button type="button" aria-label={copied ? "已复制" : "复制"} title={copied ? "已复制" : "复制"} onClick={() => void copy()}>
          {copied ? <Check size={14} /> : <Copy size={14} />}
        </button>
      </div>
      <pre><code>{code}</code></pre>
    </div>
  );
}

type MarkdownImageProps = Omit<ImgHTMLAttributes<HTMLImageElement>, "src"> & {
  src?: string;
  isStreaming?: boolean;
  loadImages: boolean;
  media: MarkdownMediaContextValue | null;
};

function MarkdownImage({ src, alt, isStreaming, loadImages, media, className, onClick, ...props }: MarkdownImageProps) {
  const localPath = useMemo(() => resolveLocalFileTarget(src, media?.baseDir), [src, media?.baseDir]);
  const cached = localPath ? media?.peekLocalImage?.(localPath) ?? null : null;
  const [resolvedUrl, setResolvedUrl] = useState<string | null>(cached);
  const [status, setStatus] = useState<"idle" | "loading" | "loaded" | "error">(
    localPath ? (cached ? "loaded" : "idle") : "loaded",
  );
  const [lightboxOpen, setLightboxOpen] = useState(false);

  useEffect(() => {
    if (!localPath || !loadImages) {
      setResolvedUrl(null);
      setStatus("loaded");
      return;
    }
    const immediate = media?.peekLocalImage?.(localPath) ?? null;
    if (immediate) {
      setResolvedUrl(immediate);
      setStatus("loaded");
      return;
    }
    if (isStreaming) {
      setResolvedUrl(null);
      setStatus("idle");
      return;
    }
    if (!media?.resolveLocalImage) {
      setResolvedUrl(null);
      setStatus("error");
      return;
    }
    let cancelled = false;
    setResolvedUrl(null);
    setStatus("loading");
    void media.resolveLocalImage(localPath)
      .then((url) => {
        if (cancelled) return;
        if (url) {
          setResolvedUrl(url);
          setStatus("loaded");
        } else {
          setStatus("error");
        }
      })
      .catch(() => {
        if (!cancelled) setStatus("error");
      });
    return () => {
      cancelled = true;
    };
  }, [localPath, loadImages, isStreaming, media]);

  if (!loadImages) return <span>{alt}</span>;
  if (!src) return null;

  if (!localPath) {
    if (isFileScheme(src)) {
      return <span className="pi-markdown-image-status is-error">{alt || src}</span>;
    }
    return <img src={src} alt={alt ?? ""} loading="lazy" className={className} onClick={onClick} {...props} />;
  }

  if (status === "error") {
    return (
      <span className="pi-markdown-image-status is-error" title={localPath}>
        {alt ? `${alt}（图片无法加载）` : "图片无法加载"}
      </span>
    );
  }

  if (!resolvedUrl) {
    return (
      <span className="pi-markdown-image-status" role="status" title={localPath}>
        {isStreaming ? (alt || "等待图片加载…") : "正在加载图片…"}
      </span>
    );
  }

  const handleImageClick = (event: MouseEvent<HTMLImageElement>) => {
    onClick?.(event);
    if (event.defaultPrevented) return;
    if (event.currentTarget.closest("a")) return;
    setLightboxOpen(true);
  };

  return (
    <>
      <img
        src={resolvedUrl}
        alt={alt ?? ""}
        title={props.title ?? (alt || localPath)}
        loading="lazy"
        className={className ? `${className} is-zoomable` : "is-zoomable"}
        onClick={handleImageClick}
        onError={() => setStatus("error")}
        {...props}
      />
      {lightboxOpen && <ImagePreview src={resolvedUrl} alt={alt ?? ""} onClose={() => setLightboxOpen(false)} />}
    </>
  );
}

export const MarkdownBody = memo(function MarkdownBody({ children, isStreaming, loadImages = true }: MarkdownBodyProps) {
  const media = useContext(MarkdownMediaContext);
  const normalized = useMemo(() => normalizeDisplayMath(children), [children]);
  const components = useMemo<Components>(() => ({
    code({ className, children: codeChildren, ...props }) {
      const language = className?.replace("language-", "").toLowerCase() ?? "";
      const raw = String(codeChildren);
      const block = className?.includes("language-") || raw.includes("\n");
      if (block) return <CodeBlock code={raw.replace(/\n$/, "")} language={language} />;
      return <code className="pi-markdown-inline-code" {...props}>{codeChildren}</code>;
    },
    pre({ children: preChildren }) {
      return <>{preChildren}</>;
    },
    a({ href, children: linkChildren, ...props }) {
      delete props.node;
      if (isFragmentHref(href)) {
        const handleFragmentClick = (event: MouseEvent<HTMLAnchorElement>) => {
          if (isStreaming) event.preventDefault();
        };
        return (
          <a href={href} {...props} onClick={handleFragmentClick}>
            {linkChildren}
          </a>
        );
      }
      const localPath = resolveLocalFileTarget(href, media?.baseDir);
      if (localPath && media?.onPreviewFile) {
        const onPreviewFile = media.onPreviewFile;
        const handleLocalClick = (event: MouseEvent<HTMLAnchorElement>) => {
          event.preventDefault();
          if (isStreaming) return;
          onPreviewFile(localPath);
        };
        return (
          <a
            href="#"
            data-local-path={localPath}
            title={props.title ?? localPath}
            {...props}
            onClick={handleLocalClick}
          >
            {linkChildren}
          </a>
        );
      }
      if (isFileScheme(href)) {
        return (
          <a
            {...props}
            onClick={(event) => event.preventDefault()}
          >
            {linkChildren}
          </a>
        );
      }
      const handleClick = (event: MouseEvent<HTMLAnchorElement>) => {
        if (!href || isStreaming) event.preventDefault();
      };
      return (
        <a
          href={href}
          {...props}
          target="_blank"
          rel="noopener noreferrer"
          onClick={handleClick}
        >
          {linkChildren}
        </a>
      );
    },
    img({ src, alt, ...props }) {
      delete props.node;
      return (
        <MarkdownImage
          src={typeof src === "string" ? src : undefined}
          alt={alt}
          isStreaming={isStreaming}
          loadImages={loadImages}
          media={media}
          {...props}
        />
      );
    },
    table({ children: tableChildren }) {
      return <div className="pi-markdown-table"><table>{tableChildren}</table></div>;
    },
  }), [isStreaming, loadImages, media]);

  return (
    <div className="pi-markdown">
      <ReactMarkdown
        remarkPlugins={markdownRemarkPlugins}
        rehypePlugins={markdownRehypePlugins}
        urlTransform={markdownUrlTransform}
        components={components}
      >
        {normalized}
      </ReactMarkdown>
    </div>
  );
});
