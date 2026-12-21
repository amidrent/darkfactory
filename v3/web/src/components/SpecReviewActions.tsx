import { useId, useLayoutEffect, useRef, useState } from "react";
import { Check, ChevronDown, FileQuestion, MessageSquarePlus, RotateCcw } from "lucide-react";
import {
  label,
  list,
  type actionableSpecReviews,
  type SpecFinding,
  type SpecReview,
  type State,
} from "../model";
import { specDecisionPayload, type FindingOutcome, type Submit } from "../owner";
import { Stamp, useAction } from "./Shared";

type Pending = ReturnType<typeof actionableSpecReviews>;

export function Comment({
  value,
  change,
  busy,
}: {
  value: string;
  change: (text: string) => void;
  busy: boolean;
}) {
  const [expanded, expand] = useState(false);
  const field = useRef<HTMLTextAreaElement>(null);
  const id = useId();
  useLayoutEffect(() => {
    if (expanded) field.current?.focus();
  }, [expanded]);
  return (
    <>
      <button
        className="plain"
        disabled={busy}
        aria-expanded={expanded}
        aria-controls={id}
        onClick={() => expand(!expanded)}
      >
        <MessageSquarePlus aria-hidden />
        {value.trim() ? "Изменить комментарий" : "Комментарий"}
      </button>
      <div id={id} hidden={!expanded} className="decision-comment">
        <label>
          Комментарий
          <textarea
            ref={field}
            rows={2}
            name="comment"
            value={value}
            disabled={busy}
            maxLength={4096}
            autoComplete="off"
            placeholder="Почему выбран этот ответ…"
            onChange={(e) => change(e.target.value)}
          />
        </label>
      </div>
    </>
  );
}

function Evidence({ review, finding, state }: {
  review: SpecReview;
  finding?: SpecFinding;
  state?: State;
}) {
  const previous = list(state?.SpecReviews)
    .filter((r) => r.Project === review.Project && r.CaseID === review.CaseID && r.Round < review.Round)
    .sort((a, b) => b.Round - a.Round);
  const at = state?.At ?? 0;
  const decisions = list(state?.Decisions).filter(
    (d) =>
      d.Actor === "owner" &&
      d.Kind === "spec_finding" &&
      d.Project === review.Project &&
      d.CaseID === review.CaseID &&
      d.Ref === (finding?.ID ?? "ROUND_CAP") &&
      d.At <= at,
  );
  return (
    <details className="decision-evidence">
      <summary><ChevronDown aria-hidden /> Материалы и история</summary>
      <div className="context">
        <code>{review.Project}</code>
        <span>Дело <code>{review.CaseID}</code></span>
        {review.RunID && <code>{review.RunID}</code>}
        <Stamp at={review.At} />
      </div>
      {review.Summary && <p className="whitespace-pre-wrap">{review.Summary}</p>}
      {finding?.EvidenceRef && <p className="whitespace-pre-wrap">{finding.EvidenceRef}</p>}
      {finding?.FoundBy?.map((author, i) => (
        <p key={author}><code>{author} {finding.RunIDs?.[i]}</code></p>
      ))}
      {finding?.RunIDs?.slice(finding.FoundBy?.length ?? 0).map((id) => (
        <p key={id}><code>{id}</code></p>
      ))}
      {review.PreviousID && <p>Предыдущее ревью: <code>{review.PreviousID}</code></p>}
      {previous.map((r) => (
        <details key={r.ID}>
          <summary><ChevronDown aria-hidden /> Раунд {r.Round} · <code>{r.ID}</code></summary>
          <Stamp at={r.At} />
          <p className="whitespace-pre-wrap">{r.Summary || r.Status}</p>
        </details>
      ))}
      {decisions.map((d) => (
        <p key={d.ID}>
          <code>{d.ID}</code> · {d.ChoiceText || label(d.Outcome ?? "")} · <Stamp at={d.At} />
          {state?.Signals?.[`decision_revoked:${d.ID}`] && " · Отозвано"}
          {state?.Signals?.[`decision_consumed:${d.ID}`] && " · Использовано"}
          {!!d.ExpiresAt && d.ExpiresAt <= at && " · Срок истёк"}
          <br />{d.Reason}
        </p>
      ))}
    </details>
  );
}

function SpecAction({
  review,
  max,
  finding,
  state,
  submit,
}: {
  review: SpecReview;
  max: number;
  finding?: SpecFinding;
  state?: State;
  submit?: Submit;
}) {
  const [comment, setComment] = useState("");
  const [option, setOption] = useState<string>();
  const field = useRef<HTMLInputElement>(null);
  const choose = useRef<HTMLButtonElement>(null);
  const choosing = option !== undefined;
  const { run, busy, error } = useAction();
  const ref = finding?.ID ?? "ROUND_CAP";
  const atCap = review.Round >= max;
  const effect = useId();
  useLayoutEffect(() => {
    if (choosing) field.current?.focus();
  }, [choosing]);
  function cancelOption() {
    setOption(undefined);
    requestAnimationFrame(() => choose.current?.focus());
  }
  function decide(outcome: FindingOutcome) {
    if (!submit || (atCap && outcome === "rejected")) return;
    void run(() =>
      submit("decide", specDecisionPayload(review, ref, outcome, comment, option ?? "")),
    );
  }
  return (
    <article className="card inbox-action" aria-label={`Ревью ${review.ID} · ${ref}`}>
      <h2>
        <FileQuestion aria-hidden />
        {finding ? "Решение по спецификации" : "Достигнут лимит раундов"}
        <code>{review.ID}</code>
      </h2>
      <section>
        <h3>Суть</h3>
        <p>
          <code>{ref}</code> · {finding
            ? finding.Category || "Нужно решение по замечанию"
            : "Для нового цикла ревью нужно снять лимит."}
        </p>
        {finding && <p className="line-clamp-2 muted">{finding.EvidenceRef || review.Summary}</p>}
      </section>
      <section>
        <h3>Контекст и файлы</h3>
        <div className="context">
          <strong>{state?.Projects?.[review.Project]?.Name || review.Project}</strong>
          <span>Раунд <span className="num">{review.Round}/{max}</span></span>
          <code>{review.SpecPath}</code>
          {review.PanelDegraded && <span className="amber">Неполная панель</span>}
        </div>
        <Evidence review={review} finding={finding} state={state} />
      </section>
      <section>
        <h3>Что сделает кнопка</h3>
        <p id={effect}>
          {finding
            ? `Запишет ответ по ${ref}, не разрешение на выпуск.`
            : "Разрешит новый цикл ревью после ответа на все замечания, но не запустит его."}
          {" "}Активное решение можно отозвать.
        </p>
      </section>
      {submit ? (
        <>
          {choosing && (
            <label>
              Свой вариант
              <input
                ref={field}
                name="option"
                value={option}
                autoComplete="off"
                maxLength={4096}
                disabled={busy}
                placeholder="Укажите решение по замечанию…"
                onChange={(e) => setOption(e.target.value)}
                onKeyDown={(event) => {
                  if (event.key === "Escape" && !busy) cancelOption();
                }}
              />
              {!option.trim() && <span className="muted">Для отправки нужен текст варианта.</span>}
            </label>
          )}
          <div className="actions" role="group" aria-label={`Решение по ${ref}`} aria-describedby={effect}>
            {finding ? (
              <>
                {!choosing && (
                  <button className="primary" disabled={busy} onClick={() => decide("approved")}>
                    <Check aria-hidden /> Одобрить
                  </button>
                )}
                <button
                  ref={choose}
                  disabled={busy || option?.trim() === ""}
                  onClick={() => (choosing ? decide("selected_option") : setOption(""))}
                  aria-expanded={choosing ? undefined : false}
                >
                  Выбрать вариант
                </button>
                {choosing && (
                  <button disabled={busy} onClick={cancelOption}>
                    Отмена
                  </button>
                )}
                {!atCap && !choosing && (
                  <button className="plain red" disabled={busy} onClick={() => decide("rejected")}>
                    Отклонить
                  </button>
                )}
              </>
            ) : (
              <button className="primary" disabled={busy} onClick={() => decide("approved")}>
                <RotateCcw aria-hidden /> Снять лимит раундов
              </button>
            )}
            <Comment value={comment} change={setComment} busy={busy} />
          </div>
          {error}
        </>
      ) : (
        <p className="muted">Только чтение. Для ответа нужен доступ к записи и связь с сервером.</p>
      )}
    </article>
  );
}

export function SpecReviewActions({ reviews, state, submit }: {
  reviews: Pending;
  state?: State;
  submit?: Submit;
}) {
  const write = state?.Writable === false ? undefined : submit;
  return reviews.flatMap(({ review, maxRounds, needsRoundCapReset, pendingDecisions }) => [
    needsRoundCapReset && (
      <SpecAction key={`${review.ID}:cap`} review={review} max={maxRounds} state={state} submit={write} />
    ),
    ...pendingDecisions.map((finding) => (
      <SpecAction
        key={`${review.ID}:finding:${finding.ID}`}
        review={review}
        max={maxRounds}
        finding={finding}
        state={state}
        submit={write}
      />
    )),
  ]);
}
