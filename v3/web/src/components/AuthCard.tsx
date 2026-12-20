import { KeyRound } from "lucide-react";

const storageKey = "df_owner_key";
export function sessionKey() {
  try {
    return sessionStorage.getItem(storageKey) ?? "";
  } catch {
    return "";
  }
}
export function saveSessionKey(value: string) {
  try {
    if (value) sessionStorage.setItem(storageKey, value);
    else sessionStorage.removeItem(storageKey);
  } catch {
    /* Private webviews can reject storage. */
  }
}

export function AuthCard({
  mini,
  invalid,
  login,
  cancel,
}: {
  mini: boolean;
  invalid: boolean;
  login: (key: string) => void;
  cancel?: () => void;
}) {
  return (
    <main className="auth card stack">
      <h1 className="flex items-center gap-3">
        <KeyRound aria-hidden /> Darkfactory
      </h1>
      {mini ? (
        <p role="alert">Сеанс недоступен. Откройте приложение заново из Telegram.</p>
      ) : (
        <>
          <p>Введите ключ владельца. Он хранится только до закрытия вкладки.</p>
          {invalid && (
            <p className="red" role="alert">
              Доступ не получен. Проверьте ключ и права на запись.
            </p>
          )}
          <form
            className="stack"
            method="post"
            onSubmit={(event) => {
              event.preventDefault();
              const input = event.currentTarget.elements.namedItem("key") as HTMLInputElement;
              if (input.value.trim()) login(input.value.trim());
            }}
          >
            <label>
              DF_OWNER_KEY
              <input
                name="key"
                autoComplete="off"
                type="password"
                required
                spellCheck={false}
                pattern=".*\S.*"
              />
            </label>
            <div className="actions">
              <button className="primary">Войти</button>
              {cancel && (
                <button type="button" onClick={cancel}>
                  Отмена
                </button>
              )}
            </div>
          </form>
        </>
      )}
    </main>
  );
}
