import { useState } from "react";
import {
  Check,
  CircleCheck,
  CircleHelp,
  History,
  MessageSquarePlus,
  ScrollText,
  ShieldAlert,
  Undo2,
} from "lucide-react";
import { actionableSpecReviews, label, list, type Decision, type Row, type State } from "../model";
import type { Submit } from "../owner";
import { Stamp, Status, useAction, usePage } from "./Shared";
import { SpecReviewActions } from "./SpecReviewActions";

export function inboxItems(state: State) {
  const questions = list(state.Questions)
    .filter((q) => q.Status === "open")
    .sort(
      (a, b) =>
        Number(b.Kind === "red_stop") - Number(a.Kind === "red_stop") || (a.At ?? 0) - (b.At ?? 0),
    );
  const reviews = actionableSpecReviews(state);
  const count = reviews.reduce(
    (n, r) => n + Number(r.needsRoundCapReset) + r.pendingDecisions.length,
    questions.length,
  );
  return { questions, reviews, count };
}

function Confirmation({
  title,
  confirm,
  cancel,
  busy,
}: {
  title: string;
  confirm: () => void;
  cancel: () => void;
  busy: boolean;
}) {
  return (
    <div className="actions confirm" role="group" aria-label={title}>
      <strong>{title}</strong>
      <button className="danger" disabled={busy} onClick={confirm}>
        Подтвердить
      </button>
      <button disabled={busy} onClick={cancel}>
        Отмена
      </button>
    </div>
  );
}

export function needsConfirmation(question: Row) {
  return question.Kind === "red_stop" || !question.Reversible;
}

export function Question({
  state,
  question: q,
  submit,
}: {
  state: State;
  question: Row;
  submit?: Submit;
}) {
  const [choice, setChoice] = useState<number>();
  const [comment, setComment] = useState("");
  const [expanded, expand] = useState(false);
  const { busy, run, error } = useAction();
  const task = state.Tasks?.[q.Task ?? ""];
  function answer(index: number) {
    if (!submit) return;
    void run(() =>
      submit("answer", {
        ID: q.ID,
        SHA: q.SHA,
        Choice: index,
        Reason: comment.trim() || q.Options?.[index].Text || "Ответ владельца",
      }),
    );
  }
  return (
    <article className="card question stack">
      <header className="spread">
        {q.Kind === "red_stop" ? (
          <span className="kind red">
            <ShieldAlert aria-hidden />
            Стоп-фактор
          </span>
        ) : (
          <span className="kind">
            <CircleHelp aria-hidden />
            Вопрос владельцу
          </span>
        )}
        <code>{q.ID}</code>
      </header>
      <h2>{q.Text}</h2>
      <div className="context">
        <strong>{state.Projects?.[q.Project]?.Name || q.Project}</strong>
        <code>{q.Task}</code>
        <span>{task?.Title}</span>
        <Stamp at={q.At} />
      </div>
      {state.Writable && submit && (
        <>
          {expanded && (
            <label>
              Комментарий
              <textarea
                rows={2}
                name="comment"
                value={comment}
                maxLength={4096}
                onChange={(e) => setComment(e.target.value)}
              />
            </label>
          )}
          {choice === undefined ? (
            <div className="actions">
              {q.Options?.map((option, index) => (
                <button
                  key={index}
                  className={option.Recommended ? "primary" : ""}
                  disabled={busy}
                  onClick={() => (needsConfirmation(q) ? setChoice(index) : answer(index))}
                >
                  {option.Recommended && <Check aria-hidden />}
                  {option.Text}
                </button>
              ))}
              <button className="plain" aria-expanded={expanded} onClick={() => expand(!expanded)}>
                <MessageSquarePlus aria-hidden />
                Комментарий
              </button>
            </div>
          ) : (
            <>
              <p>{q.Options?.[choice].Text}</p>
              <Confirmation
                title="Точно?"
                busy={busy}
                confirm={() => answer(choice)}
                cancel={() => setChoice(undefined)}
              />
            </>
          )}
          {error}
        </>
      )}
    </article>
  );
}

export function activeDecisions(state: State) {
  return list(state.Decisions)
    .filter(
      (d) =>
        d.Actor === "owner" &&
        d.At <= state.At &&
        (!d.ExpiresAt || d.ExpiresAt > state.At) &&
        !state.Signals?.[`decision_revoked:${d.ID}`] &&
        !state.Signals?.[`decision_consumed:${d.ID}`],
    )
    .sort((a, b) => b.At - a.At);
}

function DecisionRow({
  decision: d,
  state,
  submit,
}: {
  decision: Decision;
  state: State;
  submit?: Submit;
}) {
  const [confirm, setConfirm] = useState(false);
  const { run, busy, error } = useAction();
  const project = d.Project || state.Tasks?.[d.Task ?? ""]?.Project || "";
  return (
    <li className="record">
      <div className="context">
        <strong>{state.Projects?.[project]?.Name || project}</strong>
        <code>{d.ID}</code>
        <code>{d.Question || d.Ref}</code>
        <Stamp at={d.At} />
      </div>
      <div className="spread">
        <div>
          {d.Outcome && <strong>{d.ChoiceText || label(d.Outcome)}</strong>}
          <p>{d.Reason}</p>
        </div>
        {submit && !confirm && (
          <button className="plain" onClick={() => setConfirm(true)}>
            <Undo2 aria-hidden />
            Отозвать
          </button>
        )}
      </div>
      {submit && confirm && (
        <Confirmation
          title="Точно отозвать?"
          busy={busy}
          cancel={() => setConfirm(false)}
          confirm={() =>
            run(() => submit("decide/revoke", { ID: d.ID, Reason: "Отозвано владельцем" }))
          }
        />
      )}
      {error}
    </li>
  );
}

function RecentDecisions({ state, submit }: { state: State; submit?: Submit }) {
  const { rows, pager } = usePage(activeDecisions(state), 4, "Страницы решений");
  return (
    <section className="card">
      <h2>
        <History aria-hidden />
        Недавние решения
      </h2>
      {rows.length ? (
        <ul>
          {rows.map((d) => (
            <DecisionRow key={d.ID} decision={d} state={state} submit={submit} />
          ))}
        </ul>
      ) : (
        <p className="empty">Активных решений пока нет</p>
      )}
      {pager}
    </section>
  );
}

function RecentRequests({ state }: { state: State }) {
  const items = list(state.Requests).sort((a, b) => (b.Created ?? 0) - (a.Created ?? 0));
  const { rows, pager } = usePage(items, 5, "Страницы заявок");
  if (!items.length) return null;
  return (
    <section className="card requests">
      <h2>
        <ScrollText aria-hidden />
        Последние заявки
      </h2>
      <ul>
        {rows.map((r) => (
          <li key={r.ID} className="record">
            <div className="context">
              <code>{r.ID}</code>
              <span>{state.Projects?.[r.Project]?.Name || r.Project}</span>
            </div>
            <div>
              <strong>{r.Title}</strong>
              <p className="muted">{r.Outcome}</p>
            </div>
            <Status value={r.Status} />
            <Stamp at={r.Created} />
          </li>
        ))}
      </ul>
      {pager}
    </section>
  );
}

export function ActionInbox({
  state,
  items,
  submit,
}: {
  state: State;
  items: ReturnType<typeof inboxItems>;
  submit?: Submit;
}) {
  return (
    <div className="widgets inbox">
      <section className="stack" aria-label="Открытые вопросы и решения">
        {!items.count && (
          <div className="card stack">
            <h2>
              <CircleCheck aria-hidden />
              Всё разобрано
            </h2>
            <p className="muted">Сейчас нет вопросов, которые требуют вашего решения.</p>
          </div>
        )}
        {items.questions.map((q) => (
          <Question key={`${q.ID}:${q.SHA}`} question={q} state={state} submit={submit} />
        ))}
        <SpecReviewActions reviews={items.reviews} submit={state.Writable ? submit : undefined} />
      </section>
      <RecentDecisions state={state} submit={state.Writable ? submit : undefined} />
      <RecentRequests state={state} />
    </div>
  );
}
