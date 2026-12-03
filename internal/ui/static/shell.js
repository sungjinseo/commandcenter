// The Command Center console shell (plan 10 Decisions 3, 4, 6 and 7): the
// sidebar, the topbar, menus and dialogs, the theme and the language.
import { state, ANON, h, put, api, icon, s, loadRepos, hideBanner, showError, canUpload, isBusy, kv, mayOpen, SEARCH_FORMATS } from "./util.js";
import { t, getLang, setLang, onLangChange, applyServerDefault } from "./i18n.js";

const hooks = { rerender: () => {} };
const els = {};
let lastRoute = null; // the route the chrome shows, redrawn on a language change
let toastTimer = 0;

// toast shows a short notice at the bottom of the screen.
function toast(text) {
  if (!els.toast) {
    els.toast = h("div", { class: "toast", role: "status" });
    document.body.appendChild(els.toast);
  }
  els.toast.textContent = text;
  els.toast.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => els.toast.classList.remove("show"), 3000);
}

// ---- storage (best effort: private windows may throw) -----------------------

function getPref(k) {
  try { return localStorage.getItem("commandcenter." + k); } catch (e) { return null; }
}
function setPref(k, v) {
  try {
    if (v === null) localStorage.removeItem("commandcenter." + k);
    else localStorage.setItem("commandcenter." + k, v);
  } catch (e) { /* ignore */ }
}

// ---- theme (Decision 4): light → dark → system ------------------------------

const THEMES = ["light", "dark", "system"];
const THEME_ICON = { light: "sun", dark: "moon", system: "monitor" };
const themeLabel = (m) => (m === "light" ? t("theme.light") : m === "dark" ? t("theme.dark") : t("theme.system"));

function themePref() {
  const v = getPref("theme");
  return v === "light" || v === "dark" ? v : "system";
}

// applyTheme sets <html data-theme>; without it the CSS follows the system.
function applyTheme() {
  const m = themePref();
  if (m === "system") document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", m);

}
applyTheme(); // as early as possible, before the first paint of the shell

// ---- dialogs ------------------------------------------------------------------

const FOCUSABLE = "a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex='-1'])";

// modal opens a modal dialog in the concept's style. Esc, the overlay and
// the close button close it; Tab is kept inside; focus returns to the opener.
export function modal(title, body, footer, opts) {
  opts = opts || {};
  const opener = opts.returnFocus || document.activeElement;
  const titleId = "dlg-" + Math.random().toString(36).slice(2, 8);
  const closeBtn = h("button", { type: "button", class: "icon-btn", "aria-label": t("dialog.close"), title: t("dialog.close") }, icon("close"));
  const inner = h("div", { class: "modal-inner" },
    h("div", { class: "modalhead" }, h("h2", { id: titleId }, title), closeBtn),
    h("div", { class: "modalbody" }, body),
    footer ? h("div", { class: "modalfoot" }, footer) : null);
  const dlg = h("dialog", { class: "modal" + (opts.cls ? " " + opts.cls : ""), "aria-labelledby": titleId }, inner);
  let closed = false;
  const close = () => {
    if (closed) return;
    closed = true;
    if (dlg.open) dlg.close();
    dlg.remove();
    if (opts.onClose) opts.onClose();
    if (opener && opener.isConnected && typeof opener.focus === "function") opener.focus();
  };
  closeBtn.addEventListener("click", close);
  dlg.addEventListener("cancel", (ev) => { ev.preventDefault(); close(); });
  // A click on the dialog element itself (not its content) is the overlay.
  // Both the press and the release must be on the overlay, so a drag that
  // starts in a field and ends outside does not close the dialog.
  let downOnBackdrop = false;
  dlg.addEventListener("mousedown", (ev) => { downOnBackdrop = ev.target === dlg; });
  dlg.addEventListener("click", (ev) => {
    const ok = downOnBackdrop && ev.target === dlg;
    downOnBackdrop = false;
    if (ok) close();
  });
  dlg.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") { ev.preventDefault(); close(); return; }
    if (ev.key !== "Tab") return;
    const f = [...dlg.querySelectorAll(FOCUSABLE)].filter((x) => x.offsetParent !== null || x === document.activeElement);
    if (!f.length) { ev.preventDefault(); return; }
    const first = f[0], last = f[f.length - 1];
    if (ev.shiftKey && (document.activeElement === first || !dlg.contains(document.activeElement))) { ev.preventDefault(); last.focus(); }
    else if (!ev.shiftKey && (document.activeElement === last || !dlg.contains(document.activeElement))) { ev.preventDefault(); first.focus(); }
  });
  document.body.appendChild(dlg);
  dlg.showModal();
  const auto = dlg.querySelector("[autofocus]") || dlg.querySelector(FOCUSABLE);
  if (auto) auto.focus();
  return { dlg, close };
}

let loginOpen = null;

export function openLogin() {
  if (loginOpen) return;
  const user = h("input", { id: "login-user", type: "text", name: "username", autocomplete: "username", required: true, autofocus: true });
  const pass = h("input", { id: "login-pass", type: "password", name: "password", autocomplete: "current-password", required: true });
  const msg = h("div", { class: "form-msg", role: "alert" });
  const btn = h("button", { type: "submit", class: "btn primary", form: "login-form" }, t("login.submit"));
  const cancel = h("button", { type: "button", class: "btn" }, t("login.cancel"));
  const form = h("form", { id: "login-form", class: "login-form", novalidate: true },
    h("div", { class: "field" }, h("label", { for: "login-user" }, t("login.user")), user),
    h("div", { class: "field" }, h("label", { for: "login-pass" }, t("login.pass")), pass),
    msg,
    h("p", { class: "tiny muted" }, t("login.tokensNote")),
    h("div", { class: "actions end" }, cancel, btn));
  const sso = h("div", { class: "login-sso", hidden: true });
  const m = modal(t("login.title"), [form, sso], null, {
    cls: "modal-login",
    onClose: () => {
      loginOpen = null;
      if (location.hash === "#login") history.replaceState(null, "", "#browse/welcome");
    },
  });
  loginOpen = m;
  api("auth/sso").then((data) => {
    if (loginOpen !== m || !data || !Array.isArray(data.providers)) return;
    const providers = data.providers.filter((p) => p && typeof p.name === "string" && typeof p.url === "string" && p.url.startsWith("/-/sso/"));
    if (!providers.length) return;
    put(sso, h("div", { class: "login-divider" }, t("login.or")), providers.map((p) =>
      h("button", { type: "button", class: "btn", onclick: () => { location.href = p.url + "?next=" + encodeURIComponent(location.hash); } }, t("login.sso", { name: p.name }))));
    sso.hidden = false;
  }).catch(() => {}); // Older servers and instances without SSO keep the password form.
  cancel.addEventListener("click", m.close);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    msg.textContent = "";
    if (!user.value || !pass.value) {
      msg.textContent = t("login.required");
      (user.value ? pass : user).focus();
      return;
    }
    btn.disabled = true;
    try {
      await api("login", { method: "POST", body: { user: user.value.trim(), password: pass.value } }); // the server refuses names with outer spaces
      await refreshMe();
      hideBanner();
      m.close();
      hooks.rerender();
    } catch (e) {
      msg.textContent = e.status === 401 ? t("login.bad") : e.status === 429 ? t("login.wait", { s: (e.data && e.data.retryAfter) || 60 }) : e.message;
      pass.value = "";
      pass.focus();
    } finally {
      btn.disabled = false;
    }
  });
}

// ---- menus ----------------------------------------------------------------

let openMenu = null;
function closeMenu() {
  if (!openMenu) return;
  openMenu.btn.setAttribute("aria-expanded", "false");
  if (openMenu.list.matches(":popover-open")) openMenu.list.hidePopover();
  openMenu.list.hidden = true;
  openMenu = null;
}

// dropdown wires btn to a role=menu list built by build() on every open.
export function dropdown(btn, build) {
  const list = h("div", { class: "menu", role: "menu", popover: "manual", hidden: true });
  const wrap = h("div", { class: "menu-wrap" }, btn, list);
  btn.setAttribute("aria-haspopup", "menu");
  btn.setAttribute("aria-expanded", "false");
  btn.addEventListener("click", (ev) => {
    ev.stopPropagation();
    if (openMenu && openMenu.list === list) { closeMenu(); return; }
    closeMenu();
    put(list, build());
    list.hidden = false;
    list.showPopover();
    const rect = btn.getBoundingClientRect();
    list.style.left = Math.max(8, Math.min(rect.right - list.offsetWidth, innerWidth - list.offsetWidth - 8)) + "px";
    list.style.top = Math.max(8, rect.bottom + list.offsetHeight + 8 > innerHeight ? rect.top - list.offsetHeight - 8 : rect.bottom + 8) + "px";
    btn.setAttribute("aria-expanded", "true");
    openMenu = { btn, list };
    const first = list.querySelector("[role=menuitem]");
    if (first) first.focus();
  });
  list.addEventListener("click", (ev) => { if (ev.target.closest("[role=menuitem]")) closeMenu(); });
  list.addEventListener("keydown", (ev) => {
    const items = [...list.querySelectorAll("[role=menuitem]")];
    const i = items.indexOf(document.activeElement);
    if (ev.key === "ArrowDown") { ev.preventDefault(); items[(i + 1) % items.length].focus(); }
    else if (ev.key === "ArrowUp") { ev.preventDefault(); items[(i - 1 + items.length) % items.length].focus(); }
    else if (ev.key === "Tab") closeMenu();
  });
  // Esc closes the menu whether focus is on an item or on the button.
  wrap.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape" && openMenu && openMenu.list === list) { ev.preventDefault(); ev.stopPropagation(); closeMenu(); btn.focus(); }
  });
  return wrap;
}

const menuLink = (href, label, ico) => h("a", { href, role: "menuitem", class: "menu-item" }, icon(ico), h("span", null, label));
function menuButton(label, ico, onclick) {
  return h("button", { type: "button", role: "menuitem", class: "menu-item", onclick }, icon(ico), h("span", null, label));
}

// ---- topbar -----------------------------------------------------------------

const SEARCH_HASH = "#browse/search";
export const GUIDE_URL = "https://github.com/sungjinseo/commandcenter/blob/main/docs/guide.md";

// openAbout shows the product name, version and host.
function openAbout() {
  modal(t("help.about"), h("div", { class: "about" },
    h("div", { class: "brand" }, h("div", { class: "brandmark" }, brandMark()), h("div", { class: "brandtext" }, h("strong", null, "Command Center"), h("small", null, t("brand.foot")))),
    kv(t("help.version"), state.me.version || "—"), kv(t("help.host"), instanceHost())), null, { cls: "modal-small", returnFocus: els.help });
}

function buildTopbar() {
  const hdr = document.getElementById("hdr");
  els.crumb = h("nav", { class: "crumb" });
  els.drawerToggle = h("button", { type: "button", class: "icon-btn drawer-toggle", "aria-controls": "side", "aria-expanded": "false", onclick: () => setDrawer(true) }, icon("menu"));

  const q = h("input", { id: "hdr-search", type: "search", autocomplete: "off" });
  els.kbd = h("kbd", { "aria-hidden": "true" }, "/");
  const form = h("form", { class: "global-search", role: "search" }, icon("search"), q, els.kbd);
  form.addEventListener("click", (ev) => { if (ev.target !== q) q.focus(); });
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    const v = q.value.trim();
    const to = SEARCH_HASH + (v ? "=" + encodeURIComponent("keyword=" + encodeURIComponent(v)) : "");
    if (location.hash === to) hooks.rerender(); // same query: no hashchange, so re-run it
    else location.hash = to;
  });
  els.search = q;
  els.searchForm = form;

  els.lang = h("button", { type: "button", class: "btn small ghost lang-btn" });
  els.lang.addEventListener("click", () => setLang(getLang() === "ko" ? "en" : "ko"));
  els.who = h("div", { class: "who" });
  els.refresh = h("button", { type: "button", class: "icon-btn", onclick: () => hooks.rerender() }, icon("refresh"));
  els.help = h("button", { type: "button", class: "icon-btn" }, icon("help"));
  const helpMenu = dropdown(els.help, () => {
    const guide = menuLink("#", t("help.guide"), "guide");
    guide.setAttribute("href", GUIDE_URL); // a fixed off-site URL (h() keeps links same-origin)
    guide.target = "_blank";
    guide.rel = "noopener noreferrer";
    return [menuButton(t("help.about"), "info", openAbout), guide,
      state.me.admin ? menuLink("#admin/system/api", t("nav.api"), "custom") : null];
  });

  put(hdr, els.drawerToggle, els.crumb,
    h("div", { class: "top-actions" }, form, els.refresh, helpMenu, els.lang, els.who));
  applyTheme();
}

// applyTexts refreshes the language-dependent text of the static chrome.
function applyTexts() {
  const skip = document.querySelector(".skip");
  if (skip) skip.textContent = t("skip");
  els.drawerToggle.setAttribute("aria-label", t("nav.aria"));
  els.crumb.setAttribute("aria-label", t("crumb.aria"));
  els.search.placeholder = t("top.search");
  els.search.setAttribute("aria-label", t("top.search"));
  els.searchForm.title = t("top.searchHint");
  for (const [el, k] of [[els.refresh, "top.refresh"], [els.help, "help.menu"]]) { el.title = t(k); el.setAttribute("aria-label", t(k)); }
  els.lang.textContent = getLang().toUpperCase();
  els.lang.title = t("lang.title");
  els.lang.setAttribute("aria-label", t("lang.title"));
  applyTheme();
}

// renderWho draws the login button or the avatar menu. It keeps the existing
// button while the user and language are unchanged, so focus is not lost on
// every route.
function renderWho() {
  const me = state.me;
  const key = getLang() + (me.anonymous ? ":-" : ":u:" + me.user + ":" + me.admin + ":" + !!me.metrics + ":" + !!me.repositoryAdmin + ":" + JSON.stringify(me.permissions || {}));
  if (els.whoKey === key) return;
  els.whoKey = key;
  if (me.anonymous) {
    put(els.who, h("button", { type: "button", class: "btn small primary login-btn", onclick: openLogin }, icon("user"), h("span", null, t("nav.login"))));
    return;
  }
  const role = me.admin ? t("user.admin") : adminHome() ? t("user.delegated") : t("user.user");
  const initials = (me.user.replace(/[^\p{L}\p{N}]/gu, "").slice(0, 2) || "?").toUpperCase();
  const btn = h("button", { type: "button", class: "avatar", title: me.user, "aria-label": t("user.menu", { user: me.user }) }, initials);
  put(els.who, dropdown(btn, () => [
    h("div", { class: "menu-head", role: "presentation" }, h("strong", null, me.user), h("span", { class: "sub" }, role)),
    menuLink("#user/account", t("nav.account"), "user"),
    h("div", { class: "menu-sep", role: "separator" }),
    ...THEMES.map((mode) => menuButton((themePref() === mode ? "✓ " : "") + themeLabel(mode), THEME_ICON[mode], () => {
      setPref("theme", mode === "system" ? null : mode);
      applyTheme();
    })),
    h("div", { class: "menu-sep", role: "separator" }),
    menuButton(t("user.signout"), "signout", signOut),
  ]));
}

// signOut ends the session. A 401 means it was already gone; any other
// failure keeps the signed-in state and reports the error.
export async function signOut() {
  const userBtn = els.who.querySelector("button");
  try {
    await api("logout", { method: "POST" });
  } catch (e) {
    if (e.status !== 401) {
      showError(t("user.signoutFailed", { msg: e.message }));
      if (userBtn && userBtn.isConnected) userBtn.focus();
      return;
    }
  }
  state.me = ANON();
  await loadRepos(true);
  renderWho();
  const loginBtn = els.who.querySelector("button");
  if (loginBtn) loginBtn.focus(); // the Log In button replaces the avatar
  const hsh = location.hash;
  if (hsh.startsWith("#admin") || hsh.startsWith("#user")) location.hash = "#browse/welcome";
  else hooks.rerender();
}

// ---- navigation: modes, trees, breadcrumb ---------------------------------------

// The sidebar trees follow Nexus Repository's information architecture
// (modes, groups, item names and hash routes). A tree is a list of
// [group title | null, items]; an item is [href, label, icon]. They are
// built on every render, in the current language.
const BROWSE = () => [[null, [
  ["#browse/welcome", t("nav.welcome"), "dashboard"],
  ["#browse/search", t("nav.search"), "search"],
  ["#browse/browse", t("nav.browse"), "repos"],
  ["#browse/upload", t("nav.upload"), "upload"],
  ["#browse/tags", t("nav.tags"), "tag"],
]]];
const USER = () => [[null, [
  ["#user/account", t("nav.account"), "user"],
  ["#user/usertoken", t("nav.userToken"), "key"],
  ["#user/apitokens", t("nav.tokens"), "token"],
  ["#user/s3keys", t("nav.s3Keys"), "key"],
]]];
const ADMIN = () => [
  [t("nav.g.repository"), [
    ["#admin/repository/repositories", t("nav.repositories"), "repository"],
    ["#admin/repository/dashboard", t("nav.repoDashboard"), "dashboard"],
    ["#admin/repository/blobstores", t("nav.blobstores"), "blob"],
    ["#admin/repository/selectors", t("nav.selectors"), "browse"],
    ["#admin/repository/cleanuppolicies", t("nav.cleanup"), "cleanup"],
    ["#admin/repository/routingrules", t("nav.routingrules"), "custom"],
    ["#admin/repository/staging", t("nav.staging"), "move"],
  ]],
  [t("nav.g.security"), [
    ["#admin/security/privileges", t("nav.privileges"), "lock"],
    ["#admin/security/roles", t("nav.roles"), "roles"],
    ["#admin/security/users", t("nav.users"), "users"],
    ["#admin/security/anonymous", t("nav.anonymous"), "user"],
    ["#admin/security/ldap", t("nav.ldap"), "realms"],
    ["#admin/security/realms", t("nav.realms"), "realms"],
    ["#admin/security/sslcertificates", t("nav.certificates"), "cert"],
    ["#admin/security/oidc", t("nav.oidc"), "realms"],
    ["#admin/security/atlassiancrowd", t("nav.crowd"), "realms"],
    ["#admin/security/saml", t("nav.saml"), "realms"],
    ["#admin/security/rutauth", t("nav.rutauth"), "realms"],
    ["#admin/security/usertoken", t("nav.userTokens"), "key"],
    ["#admin/security/apitokens", t("nav.tokens"), "token"],
    ["#admin/security/s3keys", t("nav.s3Keys"), "key"],
  ]],
  [t("nav.g.firewall"), [
    ["#admin/firewall/settings", t("nav.vulnerability"), "shield"],
    ["#admin/firewall/quarantine", t("nav.quarantine"), "shield"],
  ]],
  [t("nav.g.support"), [
    ["#admin/support/logs", t("nav.logs"), "file"],
    ["#admin/support/activity", t("nav.activity"), "list"],
    ["#admin/support/logging", t("nav.logging"), "settings"],
    ["#admin/support/metrics", t("nav.metrics"), "health"],
    ["#admin/support/usage", t("nav.usage"), "chart"],
    ["#admin/support/supportzip", t("nav.supportzip"), "lifebuoy"],
    ["#admin/support/systeminformation", t("nav.sysinfo"), "info"],
    ["#admin/support/status", t("nav.status"), "ok"],
  ]],
  [t("nav.g.system"), [
    ["#admin/system/api", t("nav.api"), "custom"],
    ["#admin/system/configuration", t("nav.confcode"), "file"],
    ["#admin/system/emailserver", t("nav.email"), "mail"],
    ["#admin/system/http", t("nav.http"), "globe"],
    ["#admin/system/nodes", t("nav.nodes"), "box"],
    ["#admin/system/recovery", t("nav.recovery"), "lifebuoy"],
    ["#admin/system/tasks", t("nav.tasks"), "tasks"],
    ["#admin/system/webhooks", t("nav.webhooks"), "upload"],
    ["#admin/system/general", t("nav.general"), "settings"],
  ]],
];

// modeOf: the mode a route belongs to, from its prefix.
const modeOf = (key) => (key.startsWith("admin/") ? "admin" : key.startsWith("user/") ? "user" : "browse");
const modeLabel = (m) => (m === "admin" ? t("mode.admin") : m === "user" ? t("mode.user") : t("mode.browse"));

// findItem returns [group title, item] for a route, or null.
function findItem(key) {
  if (key === "browse/component") key = "browse/browse";
  if (key.startsWith("browse/search/")) key = "browse/search";
  for (const [group, items] of [...BROWSE(), ...USER(), ...ADMIN()]) {
    const it = items.find((x) => x[0] === "#" + key);
    if (it) return [group, it];
  }
  return null;
}

// screenTitle is a screen's name, as its menu item shows it.
export function screenTitle(key) {
  if (key === "browse/component") return t("comp.component");
  if (key === "login") return t("nav.login");
  const f = findItem(key);
  return f ? f[1][1] : t("notFound.title");
}

// renderCrumb draws "<mode> › <group> › <item> › <id>".
function renderCrumb(route) {
  const key = route.key || "";
  let id = route.params && route.params.length ? route.params[0] : null;
  if (key.startsWith("browse/search/")) {
    const kind = key.slice("browse/search/".length);
    id = kind === "custom" ? t("nav.searchCustom") : SEARCH_FORMATS[kind] || null;
  } else if (id === "create") {
    id = { "admin/repository/repositories": t("rf.createTitle"), "admin/repository/cleanuppolicies": t("pol.createTitle"), "admin/repository/blobstores": t("blob.createTitle"),
      "browse/tags": t("tag.createTitle"), "admin/system/tasks": t("task.createTitle"), "admin/security/users": t("access.createCrumb"), "admin/security/roles": t("access.createCrumb"),
      "admin/system/webhooks": t("wh.createTitle"), "admin/repository/selectors": t("cs.createTitle"), "admin/repository/routingrules": t("rr.createTitle") }[key] || id;
  } else if (key === "admin/system/tasks" && id === "compact-blobstore") {
    id = t("task.compact");
  }
  const f = key ? findItem(key) : null;
  const sep = () => h("span", { class: "sep", "aria-hidden": "true" }, "›");
  const up = (text) => [h("span", { class: "crumb-up" }, text), h("span", { class: "sep crumb-up", "aria-hidden": "true" }, "›")];
  const title = screenTitle(key);
  put(els.crumb,
    f ? up(modeLabel(modeOf(key))) : null,
    f && f[0] ? up(f[0]) : null,
    id ? h("a", { href: "#" + key }, title) : h("strong", { "aria-current": "page" }, title),
    id ? [sep(), h("span", { class: "crumb-id", "aria-current": "page" }, id)] : null);
}

// instanceHost is the host of the configured base URL, as the repository
// URLs carry it; before any repository is visible, the browser's host.
function instanceHost() {
  for (const r of state.repos || []) {
    try { return new URL(r.url, location.href).host; } catch (e) { /* next */ }
  }
  return location.host;
}

// ---- sidebar (Decision 6: real features only) ---------------------------------

// brandMark is the ledger mark: an ink square with a "C" and three ruled lines, one orange.
function brandMark() {
  const svg = s("svg", { viewBox: "0 0 26 26", "aria-hidden": "true", focusable: "false" });
  svg.appendChild(s("rect", { class: "bm-bg", x: 1, y: 1, width: 24, height: 24, rx: 4 }));
  svg.appendChild(s("path", { class: "bm-fg", d: "M11.5 9.5H9a3.5 3.5 0 0 0 0 7h2.5" }));
  svg.appendChild(s("path", { class: "bm-fg", d: "M15 9.5h4.5M15 13h4.5" }));
  svg.appendChild(s("path", { class: "bm-acc", d: "M15 16.5h3" }));
  return svg;
}

// adminTree is the administration tree with only the screens the user may
// open (an admin: all of them; a delegated user: those its privileges open).
const adminTree = () => ADMIN().map(([g, items]) => [g, items.filter(([href]) => mayOpen(href.slice(1)))]).filter(([, items]) => items.length);
// adminHome is the first administration screen the user may open, or null.
function adminHome() {
  const tree = state.me.anonymous ? [] : adminTree();
  return tree.length ? tree[0][1][0][0] : null;
}

// treeOf picks the tree the sidebar shows: a user without any admin screen on
// an admin route, or a visitor on a user route, sees the browse tree.
function treeOf(mode) {
  const me = state.me;
  if (mode === "admin" && adminHome()) return adminTree();
  if (mode === "user" && !me.anonymous) return USER();
  const hide = new Set();
  if (!(state.repos || []).some(canUpload)) hide.add("#browse/upload");
  if (me.anonymous) hide.add("#browse/tags"); // the tags API needs a signed-in user
  return [[null, BROWSE()[0][1].filter(([href]) => !hide.has(href))]];
}

function navLink(href, label, ico, active, cls) {
  return h("a", { href, class: "nav-link" + (cls ? " " + cls : "") + (active ? " active" : ""), title: label, "aria-current": active ? "page" : null },
    h("span", { class: "ico-wrap" }, icon(ico)), h("span", { class: "navtext" }, label));
}

// The folded sidebar groups are kept per browser by their route prefix
// ("admin/security"), which does not change with the language.
const groupId = (items) => items[0][0].slice(1).split("/").slice(0, 2).join("/");
function collapsedGroups() {
  try { return new Set(JSON.parse(getPref("navCollapsed") || "[]")); } catch (e) { return new Set(); }
}
function setCollapsedGroups(set) { setPref("navCollapsed", set.size ? JSON.stringify([...set]) : null); }

// navGroup is a titled group: its title is a button that folds and unfolds
// the group's items in place, without re-rendering the sidebar.
function navGroup(title, id, list, open) {
  list.id = "nav-g-" + id.replace(/\W/g, "-");
  list.hidden = !open;
  const btn = h("button", { type: "button", class: "nav-label nav-group", "aria-expanded": String(open), "aria-controls": list.id },
    h("span", { class: "navtext" }, title), icon("caret"));
  btn.addEventListener("click", () => {
    const now = list.hidden;
    list.hidden = !now;
    btn.setAttribute("aria-expanded", String(now));
    const set = collapsedGroups();
    if (now) set.delete(id); else set.add(id);
    setCollapsedGroups(set);
  });
  return [btn, list];
}

// searchChildren: Custom and the searches of the formats present, shown
// under Search while a search screen is open.
function searchChildren(key) {
  if (!key.startsWith("browse/search")) return null;
  const formats = new Set((state.repos || []).map((r) => r.format));
  const items = [["custom", t("nav.searchCustom")]].concat(Object.entries(SEARCH_FORMATS).filter(([f]) => formats.has(f)));
  return h("div", { class: "nav-sub" }, items.map(([kind, label]) => {
    const active = key === "browse/search/" + kind;
    return h("a", { href: "#browse/search/" + kind, class: "nav-sublink" + (active ? " active" : ""), "aria-current": active ? "page" : null }, label);
  }));
}

// modeSwitch: Browse and, for whoever may open an admin screen, Administration.
// Anyone else sees it only on a user screen, as the way back to browsing.
function modeSwitch(mode) {
  const me = state.me;
  const admin = adminHome();
  if (!admin && mode !== "user") return null;
  const btn = (m, href, ico) => h("a", { href, class: "mode-btn" + (mode === m ? " active" : ""), "aria-current": mode === m ? "true" : null }, icon(ico), h("span", null, modeLabel(m)));
  return h("nav", { class: "mode-switch", "aria-label": t("mode.aria") }, btn("browse", "#browse/welcome", "repos"),
    admin ? btn("admin", admin, "settings") : null);
}

function renderSidebar(route) {
  const side = document.getElementById("side");
  const key = route.key || "";
  const mode = modeOf(key);
  const focused = side.contains(document.activeElement) ? document.activeElement.getAttribute("href") : null;
  const old = side.querySelector(".nav-scroll");
  const top = old ? old.scrollTop : 0; // the admin tree is long: keep its scroll position
  const host = instanceHost();
  const at = "#" + key;
  const on = (href) => href === at || (href === "#browse/browse" && key === "browse/component") || (href === "#browse/welcome" && key === "login") ||
    (href === SEARCH_HASH && key.startsWith("browse/search"));
  const closed = collapsedGroups();
  const nav = h("nav", { class: "nav-scroll", "aria-label": t("nav.aria") },
    treeOf(mode).map(([title, items]) => {
      const list = h("div", { class: "nav-commands" }, items.map(([href, label, ico]) => [
        navLink(href, label, ico, on(href)),
        href === SEARCH_HASH ? searchChildren(key) : null,
      ]));
      if (!title) return list;
      // A titled group folds; the group of the open screen is always unfolded.
      const id = groupId(items);
      if (items.some(([href]) => on(href)) && closed.delete(id)) setCollapsedGroups(closed);
      return navGroup(title, id, list, !closed.has(id));
    }));
  put(side,
    h("a", { class: "brand", href: "#browse/welcome", "aria-label": t("brand.name") },
      h("div", { class: "brandmark" }, brandMark()),
      h("div", { class: "brandtext" }, h("strong", null, "Command Center"), h("small", { title: host }, host))),
    h("button", { type: "button", class: "icon-btn drawer-close", "aria-label": t("dialog.close"), onclick: () => setDrawer(false) }, icon("close")),
    modeSwitch(mode), nav,
    state.me.version ? h("div", { class: "nav-foot" }, h("span", null, "v" + state.me.version), h("span", null, t("brand.foot"))) : null);
  nav.scrollTop = top;
  const act = nav.querySelector(".nav-link.active");
  const y = act ? act.offsetTop - nav.offsetTop : 0; // both are laid out in the (fixed) sidebar
  if (act && (y < nav.scrollTop || y + act.offsetHeight > nav.scrollTop + nav.clientHeight)) nav.scrollTop = y - nav.clientHeight / 2;
  if (focused) {
    const again = [...side.querySelectorAll("a[href]")].find((a) => a.getAttribute("href") === focused);
    if (again) again.focus();
  }
}

function setDrawer(open, returnFocus = true) {
  const side = document.getElementById("side");
  const wasOpen = side.classList.contains("open");
  side.classList.toggle("open", open);
  document.body.classList.toggle("drawer-open", open);
  els.drawerBackdrop.hidden = !open;
  els.drawerToggle.setAttribute("aria-expanded", String(open));
  if (open) side.querySelector(".drawer-close").focus();
  else if (wasOpen && returnFocus) els.drawerToggle.focus();
}

// ---- the "/" shortcut (Decision 7) --------------------------------------------

function typing(el) {
  return !!el && (el.isContentEditable || /^(INPUT|SELECT|TEXTAREA)$/.test(el.tagName));
}

// focusSearch focuses the topbar search, or, where it is hidden (narrow
// screens), opens the search screen and focuses its keyword field.
function focusSearch() {
  if (els.search.offsetParent !== null) {
    els.search.focus();
    els.search.select();
    return;
  }
  const field = () => document.getElementById("sc-keyword");
  if (field()) { field().focus(); return; } // the keyword search (or Custom) is open
  location.hash = SEARCH_HASH;
  let tries = 0;
  const wait = () => {
    const f = field();
    if (f) f.focus();
    else if (++tries < 60) setTimeout(wait, 50);
  };
  setTimeout(wait, 0);
}

// ---- public -------------------------------------------------------------------

export async function refreshMe() {
  try {
    state.me = await api("me");
  } catch (e) {
    state.me = ANON();
  }
  await loadRepos(true);
  // The server's defaultLanguage applies when this browser has no stored
  // choice; a switch re-renders through the onLangChange listener.
  applyServerDefault(state.me.defaultLanguage);
}

// rerender re-runs the current route (leave callbacks, chrome, view), for a
// screen that must reload itself without a hash change.
export function rerender() { hooks.rerender(); }

// initShell builds the topbar once; rerender re-runs the current route.
export function initShell(rerender) {
  hooks.rerender = rerender;
  buildTopbar();
  els.drawerBackdrop = h("button", { type: "button", class: "drawer-backdrop", hidden: true, tabindex: -1, "aria-label": t("dialog.close"), onclick: () => setDrawer(false) });
  document.body.appendChild(els.drawerBackdrop);
  document.getElementById("side").addEventListener("click", (ev) => {
    if (ev.target.closest("a[href]")) setDrawer(false);
  });
  const mobile = matchMedia("(max-width: 900px)");
  mobile.addEventListener("change", () => setDrawer(false, false));
  applyTexts();
  state.idle = () => {
    state.pendingLang = false;
    hooks.rerender();
  };
  onLangChange(() => {
    applyTexts();
    if (lastRoute) renderChrome(lastRoute); // the sidebar, breadcrumb and menus change at once
    if (isBusy()) {
      // In-progress work (an upload, a form, a secret) must survive the toggle:
      // the screen follows on the next navigation or when the work is done.
      state.pendingLang = true;
      toast(t("lang.deferred"));
    } else {
      hooks.rerender();
    }
  });
  document.addEventListener("click", (ev) => { if (openMenu && !openMenu.list.parentNode.contains(ev.target)) closeMenu(); });
  window.addEventListener("resize", closeMenu);
  document.addEventListener("scroll", (ev) => { if (openMenu && !openMenu.list.contains(ev.target)) closeMenu(); }, true);
  document.addEventListener("keydown", (ev) => {
    const side = document.getElementById("side");
    if (side.classList.contains("open")) {
      if (ev.key === "Escape") { ev.preventDefault(); setDrawer(false); return; }
      if (ev.key === "Tab") {
        const items = [...side.querySelectorAll(FOCUSABLE)];
        const first = items[0], last = items[items.length - 1];
        if (ev.shiftKey && document.activeElement === first) { ev.preventDefault(); last.focus(); }
        else if (!ev.shiftKey && document.activeElement === last) { ev.preventDefault(); first.focus(); }
        return;
      }
    }
    if (ev.key !== "/" || ev.ctrlKey || ev.metaKey || ev.altKey || ev.defaultPrevented) return;
    if (typing(document.activeElement) || document.querySelector("dialog[open]")) return;
    ev.preventDefault();
    closeMenu();
    focusSearch();
  });
}

// ---- recovery mode: every admin screen says so while it is on ------------------

let recSeq = 0;
function renderRecovery(key) {
  if (!els.rec) {
    els.rec = h("div", { class: "notice amber rec-banner", role: "status", hidden: true });
    document.getElementById("view").before(els.rec);
  }
  const n = ++recSeq;
  if (!state.me.admin || !key.startsWith("admin/")) { els.rec.hidden = true; return; }
  api("recovery").then((d) => { if (n === recSeq) showRecovery(d); }, () => {}); // older servers have no recovery mode
}

// showRecovery puts GET /-/api/recovery's answer into the banner.
export function showRecovery(d) {
  if (!els.rec) return;
  els.rec.hidden = !(d && d.enabled);
  if (!els.rec.hidden) put(els.rec, icon("shield", "hint-ico"), h("strong", null, t("rec.banner")), " ", d.message ? d.message + " " : null,
    h("a", { href: "#admin/system/recovery" }, t("rec.manage")));
}

// renderChrome updates the topbar and sidebar for route.
export function renderChrome(route) {
  lastRoute = route;
  closeMenu();
  renderWho();
  renderSidebar(route);
  renderCrumb(route);
  renderRecovery(route.key || "");
  if (route.key === "browse/search" && route.criteria) els.search.value = route.criteria.get("keyword") || "";
}
