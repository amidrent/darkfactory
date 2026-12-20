import { useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { ChevronLeft, ChevronRight, X } from "lucide-react";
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
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    // Close before unmount so the browser can restore focus to the trigger.
    const node = dialog.current!;
    node.showModal();
    return () => node.close();
  }, []);
  return (
    <dialog ref={dialog} aria-labelledby="sheet-title" onCancel={close}>
      <header className="flex items-center justify-between gap-2">
        <h2 id="sheet-title">{title}</h2>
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
  async function run(action: () => Promise<void>) {
    if (busy) return;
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

export function ProjectFilter({ state, project, select }: Scope) {
  return project ? (
    <button className="filter" aria-label="Сбросить фильтр проекта" onClick={() => select("")}>
      {state.Projects?.[project]?.Name || project}
      <X aria-hidden />
    </button>
  ) : (
    <select
      aria-label="Проект"
      name="project"
      value={project}
      onChange={(event) => select(event.target.value)}
    >
      <option value="">Все проекты</option>
      {list(state.Projects).map((p) => (
        <option value={p.ID} key={p.ID}>
          {p.Name || p.ID}
        </option>
      ))}
    </select>
  );
}
