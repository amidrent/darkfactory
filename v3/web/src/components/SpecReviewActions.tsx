import { useState } from "react";
import { Check, FileQuestion, MessageSquarePlus, RotateCcw } from "lucide-react";
import type { actionableSpecReviews, SpecFinding, SpecReview } from "../model";
import { specDecisionPayload, type FindingOutcome, type Submit } from "../owner";
import { useAction } from "./Shared";

type Pending = ReturnType<typeof actionableSpecReviews>;

function SpecAction({
  review,
  max,
  finding,
  submit,
}: {
  review: SpecReview;
  max: number;
  finding?: SpecFinding;
  submit?: Submit;
}) {
  const [comment, setComment] = useState("");
  const [expanded, expand] = useState(false);
  const [option, setOption] = useState<string>();
  const { run, busy, error } = useAction();
  const ref = finding?.ID ?? "ROUND_CAP";
  function decide(outcome: FindingOutcome) {
    if (submit)
      void run(() =>
        submit("decide", specDecisionPayload(review, ref, outcome, comment, option ?? "")),
      );
  }
  return (
    <article className="card stack">
      <div className="context">
        <strong>{review.Project}</strong>
        <code>{review.ID}</code>
        <span>
          Раунд{" "}
          <span className="num">
            {review.Round}/{max}
          </span>
        </span>
        {review.PanelDegraded && <span className="amber">Неполная панель</span>}
      </div>
      <h2>
        {finding ? (
          <>
            <FileQuestion aria-hidden />
            {finding.Category || "Решение по спецификации"}
          </>
        ) : (
          "Достигнут лимит раундов"
        )}
      </h2>
      <details>
        <summary>
          <code>{ref}</code> Подробности
        </summary>
        <p>{review.Summary}</p>
        <p className="whitespace-pre-wrap">{finding?.EvidenceRef}</p>
        <p>
          <code>
            {review.SpecPath} {review.CaseID}
          </code>
        </p>
        {finding?.FoundBy?.map((author, i) => (
          <p key={author}>
            <code>
              {author} {finding.RunIDs?.[i]}
            </code>
          </p>
        ))}
      </details>
      {submit && (
        <>
          {expanded && (
            <label>
              Комментарий
              <textarea
                name="comment"
                rows={2}
                value={comment}
                maxLength={4096}
                onChange={(e) => setComment(e.target.value)}
              />
            </label>
          )}
          {option !== undefined && (
            <label>
              Свой вариант
              <input
                name="option"
                value={option}
                autoComplete="off"
                maxLength={4096}
                onChange={(e) => setOption(e.target.value)}
              />
            </label>
          )}
          <div className="actions">
            {finding ? (
              <>
                <button className="primary" disabled={busy} onClick={() => decide("approved")}>
                  <Check aria-hidden />
                  Одобрить
                </button>
                <button
                  aria-expanded={option !== undefined}
                  disabled={busy || option?.trim() === ""}
                  onClick={() => (option === undefined ? setOption("") : decide("selected_option"))}
                >
                  Выбрать вариант
                </button>
                {option !== undefined && (
                  <button disabled={busy} onClick={() => setOption(undefined)}>
                    Отмена
                  </button>
                )}
                {review.Round < max && (
                  <button className="plain red" disabled={busy} onClick={() => decide("rejected")}>
                    Отклонить
                  </button>
                )}
              </>
            ) : (
              <button className="primary" disabled={busy} onClick={() => decide("approved")}>
                <RotateCcw aria-hidden />
                Снять лимит раундов
              </button>
            )}
            <button className="plain" aria-expanded={expanded} onClick={() => expand(!expanded)}>
              <MessageSquarePlus aria-hidden />
              Комментарий
            </button>
          </div>
          {error}
        </>
      )}
    </article>
  );
}

export function SpecReviewActions({ reviews, submit }: { reviews: Pending; submit?: Submit }) {
  return reviews.flatMap(({ review, maxRounds, needsRoundCapReset, pendingDecisions }) => [
    needsRoundCapReset && (
      <SpecAction key={`${review.ID}:cap`} review={review} max={maxRounds} submit={submit} />
    ),
    ...pendingDecisions.map((finding) => (
      <SpecAction
        key={`${review.ID}:${finding.ID}`}
        review={review}
        max={maxRounds}
        finding={finding}
        submit={submit}
      />
    )),
  ]);
}
