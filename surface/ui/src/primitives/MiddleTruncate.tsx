import { splitMiddleTruncate } from "./middle-truncate";

export function MiddleTruncate({ text, className = "" }: { text: string; className?: string }) {
  const [head, tail] = splitMiddleTruncate(text);
  const classes = className ? `pi-middle-truncate ${className}` : "pi-middle-truncate";
  if (!tail) return <span className={classes}><span className="pi-middle-truncate-head">{head}</span></span>;
  return (
    <span className={classes}>
      <span className="pi-middle-truncate-head">{head}</span>
      <span className="pi-middle-truncate-tail">{tail}</span>
    </span>
  );
}
