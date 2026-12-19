const CLIPBOARD_TIMEOUT = 750;
const RESTORE_DELAY_SECONDS = "0.25";

const READERS = [
  { kind: "wayland", command: "wl-paste", args: ["--no-newline"] },
  { kind: "wayland", command: "wl-paste", args: [] },
  { kind: "xclip", command: "xclip", args: ["-o", "-selection", "clipboard"] },
  { kind: "xsel", command: "xsel", args: ["-ob"] },
  { kind: "pbcopy", command: "pbpaste", args: [] },
];

const WRITERS = {
  wayland: { command: "wl-copy", args: [] },
  xclip: { command: "xclip", args: ["-i", "-selection", "clipboard"] },
  xsel: { command: "xsel", args: ["-ib"] },
  pbcopy: { command: "pbcopy", args: [] },
};

let restoreGeneration = 0;

export function formatBlockquote(rawText) {
  const text = String(rawText ?? "")
    .replace(/\r\n?/g, "\n")
    .replace(/[\x00-\x08\x0b-\x1f\x7f-\x9f]/g, "")
    .replace(/^(?:[^\S\n]*\n)+/, "")
    .trimEnd();
  if (!text) return "";
  return text.split("\n").map(line => line ? `> ${line}` : ">").join("\n") + "\n\n";
}

async function readWith(exec, reader) {
  const result = await exec(reader.command, [...reader.args], { timeout: CLIPBOARD_TIMEOUT });
  if (result?.code !== 0) throw new Error(`${reader.command}_failed`);
  return String(result.stdout ?? "");
}

async function readClipboard(exec) {
  for (const reader of READERS) {
    try {
      return { reader, text: await readWith(exec, reader) };
    } catch {
      // Missing or failing platform clipboard tools are expected; try the next fixed reader.
    }
  }
  return null;
}

async function writeClipboard(exec, reader, text) {
  const writer = WRITERS[reader.kind];
  let result;
  if (writer.command === "wl-copy") {
    result = await exec(writer.command, ["--", text], { timeout: CLIPBOARD_TIMEOUT });
  } else {
    const pipeline = `printf %s "$1" | ${writer.command} ${writer.args.join(" ")}`.trim();
    result = await exec("sh", ["-c", pipeline, "df-quote", text], { timeout: CLIPBOARD_TIMEOUT });
  }
  if (result?.code !== 0) throw new Error(`${writer.command}_failed`);
}

async function restoreDelay(exec) {
  try {
    await exec("sleep", [RESTORE_DELAY_SECONDS], { timeout: CLIPBOARD_TIMEOUT });
  } catch {
    // Clipboard restoration is best-effort; a missing sleep utility must not surface as a quoting failure.
  }
}

async function restoreClipboard({ exec, reader, previous, formatted, generation, sleep }) {
  try {
    await sleep();
  } catch {
    return;
  }
  if (generation !== restoreGeneration) return;
  try {
    if (await readWith(exec, reader) !== formatted) return;
    await writeClipboard(exec, reader, previous);
  } catch {
    // Clipboard ownership is inherently racy; restoration is deliberately best-effort.
  }
}

function brief(notify, title, body) {
  notify({ title, ...(body ? { body } : {}), level: body ? "warning" : "info", timeout: 2200 });
}

export async function quoteSelectionIntoTerminal({ terminal, run, exec, notify, sleep }) {
  const generation = ++restoreGeneration;
  run("terminal.copy", { terminal });

  const captured = await readClipboard(exec);
  if (!captured) {
    brief(notify, "Clipboard unavailable", "Could not read the system clipboard");
    return false;
  }

  const previous = captured.text;
  const formatted = formatBlockquote(previous);
  if (!formatted) {
    brief(notify, "Select text to quote");
    return false;
  }

  try {
    await writeClipboard(exec, captured.reader, formatted);
  } catch {
    brief(notify, "Clipboard unavailable", "Could not write the system clipboard");
    return false;
  }

  run("terminal.paste", { terminal });
  run("terminal.clear_selection", { terminal });
  await restoreClipboard({
    exec,
    reader: captured.reader,
    previous,
    formatted,
    generation,
    sleep: sleep ?? (() => restoreDelay(exec)),
  });
  return true;
}
