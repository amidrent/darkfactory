import { useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { Check, ChevronDown, ChevronLeft, ChevronRight, Search, X } from "lucide-react";
import { denied } from "../api";
import { label, list, tone, type State } from "../model";

const format = new Intl.DateTimeFormat("ru-RU", {
  day: "numeric",
  month: "short",
  hour: "2-digit",
  minute: "2-digit",
});
export function Stamp({ at }: { at?: number }) {
  if (!at) return null;
  const date = new Date(at);
  return (
    <time dateTime={date.toISOString()} title={date.toLocaleString("ru-RU")}>
      {format.format(date)}
    </time>
  );
}

export function Status({ value }: { value: string }) {
  return <span className={`badge ${tone(value)}`}>{label(value)}</span>;
}

export function Sheet({
  title,
  close,
  children,
}: {
  title: string;
  close: () => void;
  children: ReactNode;
}) {
  const titleId = useId();
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    // Close before unmount so the browser can restore focus to the trigger.
    const node = dialog.current!;
    node.showModal();
    return () => node.close();
  }, []);
  return (
    <dialog
      ref={dialog}
      aria-labelledby={titleId}
      onCancel={(event) => {
        // Escape / platform Back must dismiss only the topmost sheet.
        event.preventDefault();
        event.stopPropagation();
        close();
      }}
      onKeyDown={(event) => {
        if (event.key !== "Tab") return;
        event.stopPropagation();
        const stops = Array.from(
          event.currentTarget.querySelectorAll<HTMLElement>(
            "button, a[href], input, textarea, summary, [tabindex]",
          ),
        ).filter(
          (el) =>
            el.tabIndex >= 0 &&
            !el.matches(":disabled, input[type=radio]:not(:checked)") &&
            el.getClientRects().length,
        );
        const edge = event.shiftKey ? stops[0] : stops.at(-1);
        if (event.target === edge) {
          event.preventDefault();
          (event.shiftKey ? stops.at(-1) : stops[0])?.focus();
        }
      }}
    >
      <header className="flex items-center justify-between gap-2">
        <h2 id={titleId}>{title}</h2>
        <button type="button" className="icon-button" aria-label="Закрыть" onClick={close}>
          <X aria-hidden />
        </button>
      </header>
      {children}
    </dialog>
  );
}

export function useAction() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const pending = useRef(false);
  async function run(action: () => Promise<void>) {
    // Two submits can arrive before React commits the disabled state.
    if (pending.current) return;
    pending.current = true;
    setBusy(true);
    setError("");
    try {
      await action();
    } catch (err) {
      setError(
        denied(err)
          ? "Сервер отклонил запрос. Проверьте доступ и данные, затем повторите."
          : "Не удалось получить ответ. Обновите данные перед повторной отправкой.",
      );
    } finally {
      pending.current = false;
      setBusy(false);
    }
  }
  return {
    busy,
    run,
    error: error && (
      <p role="alert" className="red">
        {error}
      </p>
    ),
  };
}

export function usePage<T>(items: T[], size: number, title: string) {
  const [index, setIndex] = useState(0);
  const pages = Math.ceil(items.length / size);
  const page = Math.max(0, Math.min(index, pages - 1));
  const pager = pages > 1 && (
    <div className="pager flex items-center justify-end gap-2" role="group" aria-label={title}>
      <span className="num" aria-live="polite">
        {page + 1} / {pages}
      </span>
      <button
        className="icon-button"
        aria-label="Назад"
        disabled={!page}
        onClick={() => setIndex(page - 1)}
      >
        <ChevronLeft aria-hidden />
      </button>
      <button
        className="icon-button"
        aria-label="Дальше"
        disabled={page >= pages - 1}
        onClick={() => setIndex(page + 1)}
      >
        <ChevronRight aria-hidden />
      </button>
    </div>
  );
  return { rows: items.slice(page * size, (page + 1) * size), pager, reset: () => setIndex(0) };
}

export type Scope = { state: State; project: string; select: (id: string) => void };

export function Segments<T extends string>({
  name,
  legend,
  options,
  value,
  change,
  disabled,
  description,
}: {
  name: string;
  legend: string;
  options: Record<T, string>;
  value: T;
  change: (next: T) => void;
  disabled?: boolean;
  description?: string;
}) {
  return (
    <fieldset className="choice-set" disabled={disabled} aria-describedby={description}>
      <legend>{legend}</legend>
      <div className="choices">
        {(Object.keys(options) as T[]).map((id) => (
          <label key={id}>
            <input
              type="radio"
              name={name}
              value={id}
              checked={id === value}
              onChange={() => change(id)}
            />
            {options[id]}
          </label>
        ))}
      </div>
    </fieldset>
  );
}

type ProjectOption = { ID: string; Name: string };

function ProjectList({
  options,
  project,
  choose,
  close,
}: {
  options: ProjectOption[];
  project: string;
  choose: (id: string) => void;
  close: () => void;
}) {
  const [query, search] = useState("");
  const [active, setActive] = useState<string | undefined>(project);
  const input = useRef<HTMLInputElement>(null);
  const listbox = useRef<HTMLDivElement>(null);
  const id = useId();
  const needle = query.trim().toLowerCase();
  const matches = options.filter((p) => `${p.Name} ${p.ID}`.toLowerCase().includes(needle));
  const tabStop = matches.find((p) => p.ID === active) ?? matches[0];

  useLayoutEffect(() => {
    // Don't summon the virtual keyboard on opening a phone sheet.
    if (window.matchMedia?.("(min-width: 768px) and (pointer: fine)").matches)
      input.current?.focus();
  }, []);

  function focus(index: number) {
    const buttons = listbox.current?.querySelectorAll("button");
    buttons?.[index]?.focus();
  }

  return (
    <Sheet title="Выбор проекта" close={close}>
      <div className="project-search">
        <Search aria-hidden />
        <input
          ref={input}
          role="searchbox"
          aria-label="Поиск проекта"
          aria-controls={id}
          name="project-search"
          placeholder="Название или ID…"
          autoComplete="off"
          spellCheck={false}
          enterKeyHint="search"
          value={query}
          onChange={(event) => {
            search(event.target.value);
            setActive(undefined);
          }}
          onKeyDown={(event) => {
            if (event.nativeEvent.isComposing || event.altKey || event.ctrlKey || event.metaKey)
              return;
            if (event.key === "Enter") {
              event.preventDefault();
              if (tabStop) choose(tabStop.ID);
            } else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
              event.preventDefault();
              focus(event.key === "ArrowDown" ? 0 : matches.length - 1);
            }
          }}
        />
        {query && (
          <button
            type="button"
            className="icon-button plain"
            aria-label="Очистить поиск"
            onClick={() => {
              search("");
              setActive(project);
              input.current?.focus();
            }}
          >
            <X aria-hidden />
          </button>
        )}
      </div>
      <div id={id} ref={listbox} className="project-list" role="listbox" aria-label="Проект">
        {matches.map((p, index) => (
          <button
            type="button"
            role="option"
            key={p.ID}
            aria-selected={p.ID === project}
            tabIndex={tabStop === p ? 0 : -1}
            onFocus={() => setActive(p.ID)}
            onClick={() => choose(p.ID)}
            onKeyDown={(event) => {
              const count = matches.length;
              switch (event.key) {
                case "Home":
                  focus(0);
                  break;
                case "End":
                  focus(count - 1);
                  break;
                case "ArrowDown":
                  focus((index + 1) % count);
                  break;
                case "ArrowUp":
                  focus((index + count - 1) % count);
                  break;
                default:
                  return;
              }
              event.preventDefault();
            }}
          >
            <span>{p.Name || p.ID}</span>
            {p.ID && p.Name && p.Name !== p.ID && <code>{p.ID}</code>}
            {p.ID === project && <Check aria-hidden />}
          </button>
        ))}
      </div>
      {!matches.length && (
        <p role="status" className="empty">
          Нет совпадений. Измените запрос.
        </p>
      )}
    </Sheet>
  );
}

export function ProjectPicker({
  state,
  project,
  select,
  required = false,
  disabled,
}: Scope & {
  required?: boolean;
  disabled?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const id = useId();
  const projects = list(state.Projects);
  const options = required ? projects : [{ ID: "", Name: "Все проекты" }, ...projects];
  const name = options.find((p) => p.ID === project)?.Name || project || "Выберите проект";
  return (
    <>
      {required && <label htmlFor={id}>Проект</label>}
      <div className="project-picker">
        <button
          id={id}
          type="button"
          ref={trigger}
          className={project && !required ? "filter" : undefined}
          aria-label={`Проект: ${name}`}
          aria-haspopup="dialog"
          aria-expanded={open}
          disabled={disabled || (required && !projects.length)}
          onClick={() => setOpen(true)}
        >
          <span>{name}</span>
          <ChevronDown aria-hidden />
        </button>
        {!required && project && (
          <button
            type="button"
            className="icon-button plain"
            aria-label="Сбросить фильтр проекта"
            onClick={() => {
              select("");
              trigger.current?.focus();
            }}
          >
            <X aria-hidden />
          </button>
        )}
      </div>
      {open && (
        <ProjectList
          options={options}
          project={project}
          close={() => setOpen(false)}
          choose={(id) => {
            if (id !== project) select(id);
            setOpen(false);
          }}
        />
      )}
    </>
  );
}

export { ProjectPicker as ProjectFilter };
