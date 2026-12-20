import { createRoot } from "react-dom/client";
import { App } from "./App";
import "./styles.css";

const url = new URL(location.href);
const mini = url.pathname.startsWith("/miniapp/");
const init = mini ? new URLSearchParams(url.hash.slice(1)).get("tgWebAppData") : null;
if (mini) history.replaceState(null, "", url.pathname + url.search);

createRoot(document.getElementById("root")!).render(<App mini={mini} init={init} />);

if (import.meta.env.PROD && !mini && "serviceWorker" in navigator) {
  void navigator.serviceWorker.register("/sw.js").catch(() => {
    // Storage restrictions should not prevent using the online dashboard.
  });
}
