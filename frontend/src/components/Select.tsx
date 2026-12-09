"use client";

import { Children, Fragment, isValidElement, ReactNode, useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Check, ChevronDown } from "lucide-react";

interface Option { value: string; label: string; disabled?: boolean }

const textOf = (node: ReactNode): string => {
  if (node == null || typeof node === "boolean") return "";
  if (typeof node === "string" || typeof node === "number") return String(node);
  if (Array.isArray(node)) return node.map(textOf).join("");
  if (isValidElement(node)) return textOf((node.props as { children?: ReactNode }).children);
  return "";
};
/** Reads <option> children (also inside fragments/arrays) so call sites keep the familiar markup. */
const collect = (children: ReactNode, out: Option[] = []): Option[] => {
  Children.forEach(children, child => {
    if (!isValidElement(child)) return;
    const props = child.props as { value?: string | number; disabled?: boolean; children?: ReactNode };
    if (child.type === "option") out.push({ value: String(props.value ?? textOf(props.children)), label: textOf(props.children), disabled: props.disabled });
    else if (child.type === Fragment) collect(props.children, out);
  });
  return out;
};

interface SelectProps {
  value: string | number;
  onChange: (value: string) => void;
  children: ReactNode;
  id?: string;
  className?: string;
  disabled?: boolean;
  "aria-label"?: string;
}

/** App-styled dropdown replacing the browser's native <select> popup. Keyboard: arrows, Home/End, Enter/Space, Escape, type-ahead. */
export function Select({ value, onChange, children, id, className, disabled, "aria-label": ariaLabel }: SelectProps) {
  const options = useMemo(() => collect(children), [children]);
  const current = options.findIndex(o => o.value === String(value));
  const [open, setOpen] = useState(false);
  const [highlight, setHighlight] = useState(0);
  const [pos, setPos] = useState<{ left: number; width: number; top?: number; bottom?: number; maxHeight: number } | null>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const list = useRef<HTMLUListElement>(null);
  const typed = useRef({ text: "", at: 0 });
  const listId = useId();

  const place = useCallback(() => {
    const rect = trigger.current?.getBoundingClientRect();
    if (!rect) return;
    const below = window.innerHeight - rect.bottom - 8, above = rect.top - 8;
    const up = below < 200 && above > below;
    const maxHeight = Math.max(120, Math.min(300, up ? above : below));
    setPos({ left: rect.left, width: rect.width, maxHeight, ...(up ? { bottom: window.innerHeight - rect.top + 4 } : { top: rect.bottom + 4 }) });
  }, []);
  useLayoutEffect(() => { if (open) place(); }, [open, place]);
  useEffect(() => {
    if (!open) return;
    const outside = (event: PointerEvent) => { if (!trigger.current?.contains(event.target as Node) && !list.current?.contains(event.target as Node)) setOpen(false); };
    const close = (event: Event) => { if (!list.current?.contains(event.target as Node)) setOpen(false); };
    document.addEventListener("pointerdown", outside);
    window.addEventListener("scroll", close, true);
    window.addEventListener("resize", close);
    return () => { document.removeEventListener("pointerdown", outside); window.removeEventListener("scroll", close, true); window.removeEventListener("resize", close); };
  }, [open]);
  useEffect(() => { if (open) list.current?.querySelector<HTMLElement>(`[data-index="${highlight}"]`)?.scrollIntoView({ block: "nearest" }); }, [open, highlight]);

  const show = () => { if (disabled) return; setHighlight(Math.max(current, 0)); setOpen(true); };
  const choose = (index: number) => {
    const option = options[index];
    if (!option || option.disabled) return;
    setOpen(false); trigger.current?.focus();
    if (option.value !== String(value)) onChange(option.value);
  };
  const step = (from: number, direction: 1 | -1) => {
    for (let i = from + direction; i >= 0 && i < options.length; i += direction) if (!options[i].disabled) return i;
    return from;
  };
  const onKeyDown = (event: React.KeyboardEvent) => {
    if (disabled) return;
    const key = event.key;
    if (!open) {
      if (["ArrowDown", "ArrowUp", "Enter", " "].includes(key)) { event.preventDefault(); show(); }
      return;
    }
    if (key === "Escape") { event.preventDefault(); event.stopPropagation(); setOpen(false); }
    else if (key === "Tab") setOpen(false);
    else if (key === "ArrowDown") { event.preventDefault(); setHighlight(h => step(h, 1)); }
    else if (key === "ArrowUp") { event.preventDefault(); setHighlight(h => step(h, -1)); }
    else if (key === "Home") { event.preventDefault(); setHighlight(step(-1, 1)); }
    else if (key === "End") { event.preventDefault(); setHighlight(step(options.length, -1)); }
    else if (key === "Enter" || key === " ") { event.preventDefault(); choose(highlight); }
    else if (key.length === 1 && !event.ctrlKey && !event.metaKey) {
      const now = Date.now();
      typed.current = { text: (now - typed.current.at < 700 ? typed.current.text : "") + key.toLowerCase(), at: now };
      const match = options.findIndex(o => !o.disabled && o.label.toLowerCase().startsWith(typed.current.text));
      if (match >= 0) setHighlight(match);
    }
  };

  return <div className={`ui-select${className ? ` ${className}` : ""}`}>
    <button ref={trigger} id={id} type="button" className="ui-select-trigger" role="combobox" aria-haspopup="listbox" aria-expanded={open} aria-controls={open ? listId : undefined}
      aria-label={ariaLabel} disabled={disabled} onClick={() => open ? setOpen(false) : show()} onKeyDown={onKeyDown}>
      <span className="ui-select-value">{current >= 0 ? options[current].label : ""}</span>
      <ChevronDown size={15} aria-hidden="true" className="ui-select-chevron" />
    </button>
    {open && pos && <ul ref={list} id={listId} role="listbox" className="ui-select-list" style={{ position: "fixed", left: pos.left, minWidth: pos.width, maxWidth: Math.max(pos.width, 360), top: pos.top, bottom: pos.bottom, maxHeight: pos.maxHeight }}>
      {options.map((option, index) => <li key={option.value} role="option" data-index={index} aria-selected={index === current} aria-disabled={option.disabled || undefined}
        className={`ui-select-option${index === highlight ? " highlight" : ""}`} onPointerEnter={() => setHighlight(index)} onPointerDown={event => event.preventDefault()} onClick={() => choose(index)}>
        <span>{option.label}</span>{index === current && <Check size={14} aria-hidden="true" />}
      </li>)}
    </ul>}
  </div>;
}
