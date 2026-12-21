import { useId, useLayoutEffect, useRef, useState } from "react";
import {
  Archive,
  Check,
  ChevronDown,
  CircleCheck,
  CircleHelp,
  History,
  ShieldAlert,
  Undo2,
} from "lucide-react";
import { actionableSpecReviews, label, list, type Decision, type Row, type State } from "../model";
import type { Submit } from "../owner";
import { RecentRequests, type InboxTask } from "./RequestSheet";
import { Stamp, useAction, usePage } from "./Shared";
import { Comment, SpecReviewActions } from "./SpecReviewActions";
import "../inbox.css";

type Pending = ReturnType<typeof actionableSpecReviews>;

function actionCount(reviews: Pending) {
  return reviews.reduce((n, r) => n + Number(r.needsRoundCapReset) + r.pendingDecisions.length, 0);
}

export function inboxItems(state: State) {
  const questions = list(state.Questions)
    .filter((q) => q.Status === "open")
    .sort(
      (a, b) =>
        Number(b.Kind === "red_stop") - Number(a.Kind === "red_stop") || (a.At ?? 0) - (b.At ?? 0),
    );
  const reviews: Pending = [];
  const archive: Pending = [];
  for (const item of actionableSpecReviews(state)) {
    // Book.validReviewPanel: the pre-panel format has zero seats (omitempty).
    // Never fold a degraded panel or an incomplete finding count into legacy.
    const { review } = item;
    const legacy =
      (review.PanelSize ?? 0) === 0 &&
      !review.Members?.length &&
      !review.PanelDegraded &&
      review.OpenFindings >= item.pendingDecisions.length;
    (legacy ? archive : reviews).push(item);
  }
  return {
    questions,
    reviews,
    archive,
    count: questions.length + actionCount(reviews),
    archiveCount: actionCount(archive),
  };
}

function Confirmation({
  title,
  subject,
  confirm,
  cancel,
  busy,
}: {
  title: string;
  subject: string;
  confirm: () => void;
  cancel: () => void;
  busy: boolean;
}) {
  const safe = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => safe.current?.focus(), []);
  return (
    <div
      className="actions confirm"
      role="group"
      aria-label={`${title} ${subject}`}
      onKeyDown={(event) => {
        if (event.key === "Escape" && !busy) cancel();
      }}
    >
      <strong>{title}</strong>
      <button className="danger" disabled={busy} onClick={confirm}>
        Подтвердить
      </button>
      <button ref={safe} disabled={busy} onClick={cancel}>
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
  const options = useRef<HTMLDivElement>(null);
  const effect = useId();
  const { busy, run, error } = useAction();
  const task: InboxTask | undefined = state.Tasks?.[q.Task ?? ""];
  const review = state.SpecReviews?.[task?.SpecReviewID ?? ""];
  function answer(index: number) {
    if (!state.Writable || !submit || !q.Options?.[index]) return;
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
    <article className="card question inbox-action" aria-label={`Вопрос ${q.ID}`}>
      <h2>
        {q.Kind === "red_stop" ? (
          <span className="kind red"><ShieldAlert aria-hidden /> Стоп-фактор</span>
        ) : (
          <span className="kind"><CircleHelp aria-hidden /> Вопрос владельцу</span>
        )}
        <code>{q.ID}</code>
        <Stamp at={q.At} />
      </h2>
      <section>
        <h3>Суть</h3>
        <p className="line-clamp-2">{q.Text}</p>
      </section>
      <section>
        <h3>Контекст и файлы</h3>
        <div className="context">
          <strong>{state.Projects?.[q.Project]?.Name || q.Project}</strong>
          <code>{q.Task}</code>
          <span>{task?.Title}</span>
          {review && <span>{review.ID} · Раунд {review.Round}</span>}
        </div>
        <details className="decision-evidence">
          <summary><ChevronDown aria-hidden /> Исходный вопрос и версия</summary>
          <p className="whitespace-pre-wrap">{q.Text}</p>
          <p>SHA: <code>{q.SHA}</code></p>
          {task?.Request && <p>Заявка: <code>{task.Request}</code></p>}
          {task?.SpecPath && <p>Спецификация: <code>{task.SpecPath}</code></p>}
          {!!task?.AllowedPaths?.length && (
            <p>Разрешённые пути: <code>{task.AllowedPaths.join(", ")}</code></p>
          )}
        </details>
      </section>
      <section>
        <h3>Что сделает кнопка</h3>
        <p id={effect}>
          {needsConfirmation(q) ? "После подтверждения запишет ответ" : "Сразу запишет ответ"}
          {" "}и закроет вопрос. {q.Reversible ? "Выбор обратим." : "Выбор необратим."}
        </p>
      </section>
      {state.Writable && submit && q.Options?.length ? (
        <>
          {choice === undefined ? (
            <div
              className="actions"
              ref={options}
              role="group"
              aria-label={`Ответ на ${q.ID}`}
              aria-describedby={effect}
            >
              {q.Options.map((option, index) => (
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
              <Comment value={comment} change={setComment} busy={busy} />
            </div>
          ) : (
            <>
              <p><strong>{q.Options[choice].Text}</strong></p>
              {comment.trim() && <p>{comment.trim()}</p>}
              <Confirmation
                title="Точно?"
                subject={`${q.ID}: ${q.Options[choice].Text}`}
                busy={busy}
                confirm={() => answer(choice)}
                cancel={() => {
                  setChoice(undefined);
                  requestAnimationFrame(() => options.current?.querySelectorAll("button")[choice]?.focus());
                }}
              />
            </>
          )}
          {error}
        </>
      ) : (
        <p className="muted">
          {q.Options?.length
            ? "Только чтение. Для ответа нужен доступ к записи и связь с сервером."
            : "В этом срезе нет вариантов ответа."}
        </p>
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

// Match Stamp's local calendar, including the year. Group before pagination.
const calendar = new Intl.DateTimeFormat("ru-RU", { dateStyle: "medium" });
export function decisionGroups(state: State) {
  const groups = Map.groupBy(activeDecisions(state), (d) =>
    JSON.stringify([calendar.format(d.At), d.Reason]),
  );
  return Array.from(groups, ([key, decisions]) => ({ key, decisions }));
}

function RevokeEffect({
  state,
  decision: d,
  project,
}: {
  state: State;
  decision: Decision;
  project: string;
}) {
  const subject = d.Question || d.Ref || d.Task;
  // Show only a round that was on record when this decision was made.
  const review = d.CaseID && list(state.SpecReviews)
    .filter((r) => r.CaseID === d.CaseID && r.Project === project && r.At <= d.At)
    .sort((a, b) => b.Round - a.Round)[0];
  const question = d.Question && state.Questions?.[d.Question];
  return (
    <>
      <h3>Суть</h3>
      <p>Отзыв решения <code>{d.ID}</code>{subject && <> по <code>{subject}</code></>}</p>
      <h3>Контекст и файлы</h3>
      <p>{project || "Проект не указан"} <code>{d.CaseID || d.Task} {d.SHA}</code></p>
      {review && (
        <p><code>{review.ID}</code> · Раунд {review.Round} · <code>{review.SpecPath}</code></p>
      )}
      {question && <p className="whitespace-pre-wrap">{question.Text}</p>}
      <h3>Что сделает кнопка</h3>
      <p>Запишет отзыв {d.ID} без возможности отмены. Уже выполненные действия сохранятся.</p>
    </>
  );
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
  const trigger = useRef<HTMLButtonElement>(null);
  const { run, busy, error } = useAction();
  const project = d.Project || state.Tasks?.[d.Task ?? ""]?.Project || "";
  const subject = d.Question || d.Ref || d.Task;
  return (
    <div className="decision-row">
      <div className="spread">
        <div className="context">
          <strong>{state.Projects?.[project]?.Name || project}</strong>
          <code>{d.ID}</code>
          <code>{subject}</code>
          {d.Outcome && <span>{d.ChoiceText || label(d.Outcome)}</span>}
          <Stamp at={d.At} />
        </div>
        {submit && !confirm && (
          <button
            ref={trigger}
            className="plain"
            aria-label={`Отозвать ${d.ID}`}
            onClick={() => setConfirm(true)}
          >
            <Undo2 aria-hidden /> Отозвать
          </button>
        )}
      </div>
      {submit && confirm && (
        <div className="revoke-effect">
          <RevokeEffect state={state} decision={d} project={project} />
          <Confirmation
            title="Точно отозвать?"
            subject={d.ID}
            busy={busy}
            cancel={() => {
              setConfirm(false);
              requestAnimationFrame(() => trigger.current?.focus());
            }}
            confirm={() => run(() => submit("decide/revoke", { ID: d.ID, Reason: "Отозвано владельцем" }))}
          />
        </div>
      )}
      {error}
    </div>
  );
}

function RecentDecisions({ state, submit }: { state: State; submit?: Submit }) {
  const { rows, pager } = usePage(decisionGroups(state), 4, "Страницы решений");
  return (
    <section className="card recent-decisions">
      <h2><History aria-hidden /> Недавние решения</h2>
      {rows.length ? (
        <ul>
          {rows.map(({ key, decisions }) => (
            <li key={key} className="record">
              <p className="whitespace-pre-wrap">{decisions[0].Reason}</p>
              {decisions.length === 1 ? (
                <DecisionRow key={decisions[0].ID} decision={decisions[0]} state={state} submit={submit} />
              ) : (
                <details>
                  <summary>
                    <ChevronDown aria-hidden /> {calendar.format(decisions[0].At)} · Решения ({decisions.length})
                  </summary>
                  {decisions.map((d) => (
                    <DecisionRow key={d.ID} decision={d} state={state} submit={submit} />
                  ))}
                </details>
              )}
            </li>
          ))}
        </ul>
      ) : (
        <p className="empty">Активных решений пока нет</p>
      )}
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
  const [expanded, expand] = useState(false);
  const id = useId();
  const write = state.Writable ? submit : undefined;
  return (
    <div className="widgets inbox">
      <section className="inbox-actions" aria-label="Открытые вопросы и решения">
        {items.count ? (
          <h2>Нужно сейчас <span className="num">{items.count}</span></h2>
        ) : (
          <h2 className="card"><CircleCheck aria-hidden /> Сейчас нет новых вопросов</h2>
        )}
        {items.questions.map((q) => (
          <Question key={`${q.ID}:${q.SHA}`} question={q} state={state} submit={write} />
        ))}
        <SpecReviewActions reviews={items.reviews} state={state} submit={write} />
        {!!items.archiveCount && (
          <>
            <button
              className="plain archive-toggle"
              aria-controls={id}
              aria-expanded={expanded}
              onClick={() => expand(!expanded)}
            >
              <Archive aria-hidden /> Архив прошлых ({items.archiveCount}) <ChevronDown aria-hidden />
            </button>
            <div hidden={!expanded} id={id}>
              <p className="muted">Здесь остаются открытые вопросы из ревью до введения панелей.</p>
              <SpecReviewActions reviews={items.archive} state={state} submit={write} />
            </div>
          </>
        )}
      </section>
      <RecentRequests state={state} />
      <RecentDecisions state={state} submit={write} />
    </div>
  );
}
