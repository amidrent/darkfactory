import { View, div, svg, image } from "gpui-kit";
import { h_flex, v_flex } from "gpui-base";
import { theme, spaces, panes, knownAgents, run, openOverlay, closeOverlay, props, window, keys, shared, setShared, notify } from "herdr";
import { rolesForSpace, roleTarget, roleArgs } from "./roles.js";

// The last agents each machine reported, shown at once while knownAgents() checks again.
const KNOWN = "new-menu.agents";

function shortcut(name) {
  const k = keys().find(b => b.section === "global" && b.action === name);
  if (!k?.keys.trim()) return "";
  const mac = window()?.platform === "macos";
  const names = mac ? { ctrl: "⌃", alt: "⌥", shift: "⇧", cmd: "⌘", fn: "fn" } : { ctrl: "Ctrl", alt: "Alt", shift: "Shift", cmd: "Super", fn: "Fn" };
  const alias = { secondary: mac ? "cmd" : "ctrl", super: "cmd", win: "cmd" };
  return k.keys.trim().split(/\s+/).map(stroke => {
    const parts = stroke.split("-");
    let key = parts.pop();
    if (key === "") { key = "-"; parts.pop(); }
    const held = new Set(parts.map(m => alias[m.toLowerCase()] ?? m.toLowerCase()));
    if (/^[A-Z]$/.test(key)) held.add("shift");
    const label = key.length === 1 ? key.toUpperCase() : key[0].toUpperCase() + key.slice(1).toLowerCase();
    return [...Object.keys(names).filter(m => held.has(m)).map(m => names[m]), label].join(mac ? "" : "+");
  }).join(" ");
}

function roleLaunchArgs(spaceId, roleId, resume = false) {
  const target = roleTarget(shared("df.roles"), spaces(), spaceId, roleId);
  return target ? roleArgs(target.space, target.role, resume) : null;
}

function roleUnavailable() {
  notify({
    title: "Role unavailable",
    body: "The declarative role registry changed or is invalid",
    level: "warning",
    timeout: 3500,
  });
}
export default class NewMenu extends View {
  init(_props, cx) {
    const machine = spaces().find(s => s.active)?.machine;
    const where = machine ?? "";
    this.agents = shared(KNOWN)?.[where] ?? [];
    this.handle = cx.focus_handle();
    this.handle.focus();
    cx.spawn(async cx => {
      try {
        this.agents = await knownAgents({ on: machine });
        setShared(KNOWN, { ...shared(KNOWN), [where]: this.agents });
      }
      catch { this.failed = true; }
      cx.notify();
    });
  }
  row(id, icon, name, action, hint = "", enabled = true) {
    const t = theme();
    return h_flex().id(id).h(31).px(9).gap(10).rounded(7).items_center().flex_none()
      .text_color(enabled ? t.foreground : t.dim).when(enabled, el => el.hover(s => s.bg(t.selected)))
      .on_click(() => { if (enabled) { closeOverlay(props().overlay); action(); } })
      .child(icon).child(div().flex_1().child(name)).child(div().text_size(11).text_color(t.dim).child(hint));
  }
  render() {
    const t = theme();
    const space = spaces().find(s => s.active);
    const roles = rolesForSpace(shared("df.roles"), space);

    // Installed agents only (hide gray "not installed" items), deduplicated by executable
    const seenCmd = new Set();
    const installed = this.agents.filter(a => {
      if (!a.installed) return false;
      const sig = `${a.name.toLowerCase()}|${(a.run ?? []).join(" ")}`;
      if (seenCmd.has(sig)) return false;
      seenCmd.add(sig);
      return true;
    });

    const roleRows = roles.reduce((count, role) => count + 1 + (role.allowContinue === true ? 1 : 0), 0);
    const agentRows = Math.max(1, installed.length + (this.failed ? 1 : 0));
    const totalH = Math.min(540, 200 + (roleRows + agentRows) * 31);

    return v_flex().min_h(0).w_full().h(totalH).bg(t.popover).p(5).text_size(12.8)
      .id("new-menu").track_focus(this.handle)
      .on_key_down((e) => {
        if (e.modifiers.control || e.modifiers.platform || e.modifiers.alt) return;
        const agent = /^[1-9]$/.test(e.key) ? installed[Number(e.key) - 1] : null;
        if (!agent) return;
        closeOverlay(props().overlay);
        run("tab.new", { name: agent.name, space: space?.id, argv: agent.run });
      })
      .child(this.row("terminal", svg("icons/shell.svg").size(14), "Terminal", () => run("tab.new", { space: space?.id }), shortcut("tab.new")))
      .when(roles.length > 0, el => el
        .child(div().px(9).pt(8).pb(4).text_size(11).text_color(t.dim).child(`Roles${space?.name ? ` · ${space.name}` : ""}`))
        .children(roles.flatMap(role => [
          this.row(`role-${role.id}-new`, image("icons/antigravity.svg").size(14), role.label,
            () => {
              const args = roleLaunchArgs(space?.id, role.id, false);
              if (args) run("tab.new", args);
              else roleUnavailable();
            }, "fresh"),
          ...(role.allowContinue === true ? [this.row(`role-${role.id}-resume`, image("icons/antigravity.svg").size(14), `${role.label} (Continue)`,
            () => {
              const args = roleLaunchArgs(space?.id, role.id, true);
              if (args) run("tab.new", args);
              else roleUnavailable();
            }, "resume")] : []),
        ])))
      .child(div().h(1).mx(4).my(5).bg(t.border))
      .child(div().px(9).pt(4).pb(4).text_size(11).text_color(t.dim).child("Start an agent"))
      .child(v_flex().flex_1().min_h(0).overflow_y_scrollbar()
        .children(installed.map((a, i) => this.row(a.key, a.tint ? svg(a.icon).size(14).text_color(t.foreground) : image(a.icon).size(14), a.name,
          () => run("tab.new", { name: a.name, space: space?.id, argv: a.run }), i < 9 ? String(i + 1) : "", true)))
        .when(this.failed || this.agents.length === 0, el => el.child(div().px(9).py(6).text_color(t.dim).child(this.failed ? "Could not check installed agents" : "Checking installed agents…"))))
      .child(div().h(1).mx(4).my(5).bg(t.border))
      .child(this.row("space", div().w(14).child("+"), "New space", () => run("space.new"), shortcut("space.new")))
      .child(this.row("worktree", svg("mods/workspace-chrome/branch.svg").size(14), "New worktree…", () => openOverlay({ mod: "worktree", kind: "dialog", width: 460, height: 280, props: { space: space?.id, folder: panes().find(p => p.focused)?.cwd, action: "new" } }), "", Boolean(space)))
      .child(this.row("worktree-open", svg("mods/workspace-chrome/branch.svg").size(14), "Open worktree\u2026", () => openOverlay({ mod: "worktree", kind: "dialog", width: 560, height: 480, props: { space: space?.id, folder: panes().find(p => p.focused)?.cwd, action: "open" } }), "", Boolean(space)));
  }
}
