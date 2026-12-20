import { useState } from "react";
import { Info, Plus } from "lucide-react";
import { list, profiles, type State } from "../model";
import type { Submit } from "../owner";
import { Sheet, useAction } from "./Shared";

const available = profiles.filter((p) => p.id !== "research");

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
  const initial = (id: string) =>
    available.find((p) => p.id === state.Projects?.[id]?.DefaultProfile)?.id ?? "feature";
  const [project, setProject] = useState(projects[0]?.ID ?? "");
  const [profile, setProfile] = useState<string>(() => initial(project));
  const [text, setText] = useState("");
  const [outcome, setOutcome] = useState("");
  const { run, busy, error } = useAction();
  return (
    <Sheet title="Новая задача" close={close}>
      <form
        className="stack"
        onSubmit={(event) => {
          event.preventDefault();
          if (!submit || !text.trim() || !outcome.trim()) return;
          void run(async () => {
            await submit("request", {
              Project: project,
              Text: text.trim(),
              Outcome: outcome.trim(),
              Profile: profile,
            });
            close();
          });
        }}
      >
        <label>
          Проект
          <select
            name="project"
            required
            value={project}
            onChange={(e) => {
              setProject(e.target.value);
              setProfile(initial(e.target.value));
            }}
          >
            {projects.map((p) => (
              <option value={p.ID} key={p.ID}>
                {p.Name || p.ID}
              </option>
            ))}
          </select>
        </label>
        <label>
          Профиль
          <select name="profile" value={profile} onChange={(e) => setProfile(e.target.value)}>
            {available.map((p) => (
              <option value={p.id} key={p.id}>
                {p.label}
              </option>
            ))}
          </select>
        </label>
        {profile !== "quick" && (
          <p className="info">
            <Info aria-hidden />
            Simplify: одна автоматическая попытка упрощения после ревью, если она доступна.
          </p>
        )}
        <label>
          Описание задачи
          <textarea
            required
            name="text"
            rows={3}
            placeholder="Что нужно сделать…"
            value={text}
            maxLength={4096}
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
            maxLength={4096}
            onChange={(e) => setOutcome(e.target.value)}
          />
        </label>
        {error}
        {!submit && (
          <p className="amber" role="alert">
            Нет связи. Заявку можно будет отправить после подключения.
          </p>
        )}
        <button
          className="primary"
          disabled={busy || !submit || !state.Projects?.[project] || !text.trim() || !outcome.trim()}
        >
          <Plus aria-hidden />
          {busy ? "Отправляем…" : "Создать задачу"}
        </button>
      </form>
    </Sheet>
  );
}
