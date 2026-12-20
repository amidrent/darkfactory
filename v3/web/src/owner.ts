import { apiURL, HttpError } from "./api";
import type { SpecReview } from "./model";

export type OwnerPath = "request" | "answer" | "decide" | "decide/revoke";
export type Submit = (path: OwnerPath, body: object) => Promise<void>;

export type FindingOutcome = "approved" | "rejected" | "selected_option";

export function specDecisionPayload(
  review: SpecReview,
  ref: string,
  outcome: FindingOutcome,
  comment: string,
  choice: string,
) {
  if (outcome === "selected_option" && !choice.trim())
    throw Error("Укажите вариант");
  return {
    Project: review.Project,
    Kind: "spec_finding",
    CaseID: review.CaseID,
    Ref: ref,
    Outcome: outcome,
    Reason:
      comment.trim() ||
      (ref === "ROUND_CAP"
        ? "Owner approved round-cap reset via Observatory"
        : "Owner decision via Observatory"),
    ...(outcome === "selected_option" ? { ChoiceText: choice.trim() } : {}),
  };
}

export async function postOwnerAction(
  path: OwnerPath,
  body: object,
  demo: boolean,
  headers: Record<string, string>,
  mini = false,
) {
  const res = await fetch(apiURL({ mini, mode: demo ? "demo" : "live" }, path), {
    method: "POST",
    credentials: "same-origin",
    redirect: "error",
    headers: { ...headers, "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!res.ok) throw new HttpError(res.status);
}
