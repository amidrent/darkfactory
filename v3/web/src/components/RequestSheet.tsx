import { useLayoutEffect, useRef, useState } from "react";
import { ChevronDown, ChevronRight, ScrollText } from "lucide-react";
import { label, list, numericID, type Proof, type Row, type State, type Task } from "../model";
import { Sheet, Stamp, Status, usePage } from "./Shared";

// Optional fields in the Book task projection, not yet in the shared Task type.
export type InboxTask = Task & {
  DoD?: string;
  AllowedPaths?: string[];
  SpecPath?: string;
  SpecReviewID?: string;
};

function Receipt({ proof }: { proof: Proof }) {
  return (
    <details>
      <summary>
        <ChevronDown aria-hidden /> Квитанция <code>{proof.ID}</code>
        <Stamp at={proof.At} />
      </summary>
      <dl className="receipt-facts">
        {[
          ["SHA", proof.SHA],
          ["L1", proof.L1],
          ["5A", proof.L2Spec],
          ["5B", proof.L2Skipped ? "Пропущено" : proof.L2],
          ["Гигиена", proof.Hygiene],
          ["Слияние", proof.Merge],
        ].map(([name, value]) => (
          <div key={name}>
            <dt>{name}</dt>
            <dd><code>{value || "Нет отметки"}</code></dd>
          </div>
        ))}
      </dl>
      {proof.Failed && <p className="red">Сбой выпуска: {proof.Failed}</p>}
    </details>
  );
}

export function RequestSheet({
  state,
  request,
  close,
}: {
  state: State;
  request: Row;
  close: () => void;
}) {
  const tasks: InboxTask[] = list(state.Tasks)
    .filter((t) => t.Request === request.ID && t.Project === request.Project)
    .sort((a, b) => numericID(a.ID) - numericID(b.ID));
  const proofs = Map.groupBy(list(state.Proofs), (p) => p.Task);
  // Intake writes a request-level Word in the same transaction. Later priority
  // notes and answers are not the original; some projections omit Words entirely.
  const intake = list(state.Words).filter(
    (word: Row & { Decision?: string }) =>
      word.Request === request.ID &&
      !word.Task &&
      !word.Decision &&
      word.At !== undefined &&
      word.At === request.Created,
  );
  const original = intake.length === 1 ? intake[0].Text : undefined;
  return (
    <Sheet title={`Заявка ${request.ID}`} close={close}>
      <div className="request-detail stack" role="region" aria-label="Содержание заявки" tabIndex={0}>
        <section>
          <h3>{request.Title || request.ID}</h3>
          <div className="context">
            <strong>{state.Projects?.[request.Project]?.Name || request.Project}</strong>
            <Status value={request.Status} />
            {request.Profile && <span>{label(request.Profile)}</span>}
            <Stamp at={request.Created} />
            {!!request.Closed && <span>Закрыта: <Stamp at={request.Closed} /></span>}
          </div>
        </section>
        <section>
          <h3>Ожидаемый результат</h3>
          <p className="whitespace-pre-wrap">{request.Outcome || "Не указан"}</p>
          {original ? (
            <details>
              <summary><ChevronDown aria-hidden /> Оригинал заявки</summary>
              <p className="whitespace-pre-wrap">{original}</p>
            </details>
          ) : (
            <p className="muted">В этом срезе нет оригинала заявки.</p>
          )}
        </section>
        <section>
          <h3>Тикеты и квитанции</h3>
          {!tasks.length ? (
            <p className="muted">В этом срезе нет тикетов и критериев приёмки.</p>
          ) : (
            <p className="muted">Квитанция сама по себе не подтверждает выкладку.</p>
          )}
          <ul>
            {tasks.map((task) => (
              <li key={task.ID} className="request-ticket">
                <div className="context">
                  <code>{task.ID}</code>
                  <strong>{task.Title}</strong>
                  <Status value={task.Status} />
                </div>
                <p className="whitespace-pre-wrap">Критерии приёмки: {task.DoD || "не указаны"}</p>
                {proofs.get(task.ID)?.map((proof) => <Receipt key={proof.ID} proof={proof} />) ?? (
                  <p className="muted">Нет данных о квитанциях</p>
                )}
              </li>
            ))}
          </ul>
        </section>
      </div>
    </Sheet>
  );
}

export function RecentRequests({ state }: { state: State }) {
  const items = list(state.Requests).sort(
    (a, b) => (b.Created ?? 0) - (a.Created ?? 0) || numericID(b.ID) - numericID(a.ID),
  );
  const { rows, pager } = usePage(items, 5, "Страницы заявок");
  const [selected, select] = useState<string>();
  const heading = useRef<HTMLHeadingElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  // Keep only the ID in memory: a live refresh can change the row, remove it
  // or move the trigger to another page while the dialog is open.
  const request = selected ? state.Requests?.[selected] : undefined;
  useLayoutEffect(() => {
    if (selected && request) {
      const back = () => select(undefined);
      window.addEventListener("popstate", back);
      return () => window.removeEventListener("popstate", back);
    }
    if (selected) close();
    if (trigger.current) {
      if (!trigger.current.isConnected) (heading.current ?? document.getElementById("desk"))?.focus();
      trigger.current = null;
    }
  }, [selected, request]);
  function close() {
    select(undefined);
    if (history.state?.requestSheet) history.back();
  }
  if (!items.length) return null;
  return (
    <section className="card requests">
      <h2 ref={heading} tabIndex={-1}>
        <ScrollText aria-hidden /> Последние заявки <span className="num">{items.length}</span>
      </h2>
      <ul>
        {rows.map((r) => (
          <li key={r.ID}>
            <button
              className="request-row"
              aria-label={`Заявка ${r.ID}: ${r.Title || r.Project}`}
              aria-haspopup="dialog"
              onClick={(event) => {
                // A second click can arrive before React commits the selection.
                if (trigger.current) return;
                trigger.current = event.currentTarget;
                trigger.current.focus({ preventScroll: true });
                history.pushState({ requestSheet: true }, "");
                select(r.ID);
              }}
            >
              <span className="context">
                <code>{r.ID}</code>
                <span>{state.Projects?.[r.Project]?.Name || r.Project}</span>
                <Stamp at={r.Created} />
              </span>
              <strong className="line-clamp-2">{r.Title || r.ID}</strong>
              <Status value={r.Status} />
              <span className="request-outcome line-clamp-2">{r.Outcome}</span>
              <ChevronRight aria-hidden />
            </button>
          </li>
        ))}
      </ul>
      {pager}
      {request && <RequestSheet state={state} request={request} close={close} />}
    </section>
  );
}
