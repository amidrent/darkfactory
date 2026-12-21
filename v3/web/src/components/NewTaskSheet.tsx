import { useId, useRef, useState } from "react";
import { Info, Plus } from "lucide-react";
import { label, list, type State } from "../model";
import type { Submit } from "../owner";
import { ProjectPicker, Segments, Sheet, useAction } from "./Shared";

const profiles = { quick: label("quick"), feature: label("feature"), hardened: label("hardened") };
type Profile = keyof typeof profiles;
const limit = 4096;

function issue(value: string, missing: string) {
  if (!value.trim()) return missing;
  if (value.length > limit) return `Сократите текст до ${limit} символов.`;
  if (value.includes("\0")) return "Удалите нулевой символ из текста.";
  return "";
}

function selected(catalog: HTMLDataListElement) {
  return Array.from(catalog.options).find((option) => option.selected)?.value;
}

export function NewTaskSheet({
  state,
  submit,
  close,
}: {
  state: State;
  submit?: Submit;
  close: () => void;
}) {
  const projects = list(state.Projects);
  function initial(id: string): Profile {
    const value = state.Projects?.[id]?.DefaultProfile;
    return value && Object.hasOwn(profiles, value) ? (value as Profile) : "feature";
  }
  const projectList = useRef<HTMLDataListElement>(null);
  const profileList = useRef<HTMLDataListElement>(null);
  const id = useId();
  const [project, setProject] = useState(projects[0]?.ID ?? "");
  const [profile, setProfile] = useState(() => initial(project));
  const [text, setText] = useState("");
  const [outcome, setOutcome] = useState("");
  const { run, busy, error } = useAction();
  const textIssue = issue(text, "Опишите задачу.");
  const outcomeIssue = issue(outcome, "Укажите ожидаемый результат.");
  const reason = !submit
    ? "Нет связи. Заявку можно будет отправить после подключения."
    : !projects.length
      ? "Нет подключённых проектов."
      : !project || state.Projects?.[project]?.ID !== project
        ? "Проект больше недоступен. Выберите другой проект."
        : textIssue || outcomeIssue;
  return (
    <Sheet title="Новая задача" close={close}>
      <form
        className="stack"
        aria-busy={busy}
        onSubmit={(event) => {
          event.preventDefault();
          const form = event.currentTarget;
          if (!submit || busy || reason || form.querySelector("dialog[open]")) return;
          // Resolve both controls from the rendered option catalogs, not free-form search text.
          const Project = selected(projectList.current!);
          const Profile = selected(profileList.current!);
          if (Project !== project || Profile !== profile) return;
          void run(async () => {
            await submit("request", {
              Project,
              Text: text.trim(),
              Outcome: outcome.trim(),
              Profile,
            });
            // The operator may have dismissed this sheet and opened another one.
            if (form.isConnected) close();
          });
        }}
      >
        <div className="task-project">
          <datalist ref={projectList}>
            {projects.map((p) => (
              <option key={p.ID} value={p.ID} selected={project === p.ID}>
                {p.Name || p.ID}
              </option>
            ))}
          </datalist>
          <ProjectPicker
            required
            disabled={busy}
            state={state}
            project={project}
            select={(next) => {
              setProject(next);
              setProfile(initial(next));
            }}
          />
        </div>
        <div className="task-profile">
          <datalist ref={profileList}>
            {Object.entries(profiles).map(([key, name]) => (
              <option key={key} value={key} selected={profile === key}>
                {name}
              </option>
            ))}
          </datalist>
          <Segments
            name="profile"
            legend="Профиль"
            options={profiles}
            value={profile}
            change={setProfile}
            disabled={busy}
            description={`${id}-effect`}
          />
          <p id={`${id}-effect`} className="info" aria-live="polite">
            <Info aria-hidden />
            {profile === "quick"
              ? "Для небольшой правки, без автоматического упрощения."
              : "Simplify: одна автоматическая попытка упрощения после ревью, если она доступна."}
          </p>
        </div>
        <label>
          Описание задачи
          <textarea
            required
            name="text"
            rows={3}
            placeholder="Что нужно сделать…"
            value={text}
            maxLength={limit}
            autoComplete="off"
            disabled={busy}
            aria-invalid={!!text && !!textIssue}
            aria-describedby={textIssue ? `${id}-reason` : undefined}
            onChange={(e) => setText(e.target.value)}
          />
        </label>
        <label>
          Ожидаемый результат
          <textarea
            required
            name="outcome"
            rows={2}
            placeholder="Как проверить результат…"
            value={outcome}
            maxLength={limit}
            autoComplete="off"
            disabled={busy}
            aria-invalid={!!outcome && !!outcomeIssue}
            aria-describedby={!textIssue && outcomeIssue ? `${id}-reason` : undefined}
            onChange={(e) => setOutcome(e.target.value)}
          />
        </label>
        {error}
        {reason && (
          <p
            id={`${id}-reason`}
            className={submit ? "muted" : "amber"}
            role={submit ? "status" : "alert"}
          >
            {reason}
          </p>
        )}
        <button
          type="submit"
          className="primary"
          disabled={busy || !!reason}
          aria-describedby={reason ? `${id}-reason` : undefined}
        >
          <Plus aria-hidden />
          {busy ? "Отправляем…" : "Создать задачу"}
        </button>
      </form>
    </Sheet>
  );
}
