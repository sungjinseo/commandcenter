// Browse: the repository list, the lazy tree browser, and the component and
// asset detail views (search reuses the detail views). Plan 10 Decision 8
// gives the layout; the tree, deletion and history rules are plan 8's.
import {
  state, h, put, api, APIError, apiRepo, enc, encPath, browseLink, searchLink, adminRepoLink, s3Endpoint, fmtBytes, fmtNum, fmtDate, alive,
  fmtBadge, typeBadge, fmtTile, nameCell, onlineBadge, FORMATS, FORMAT_NAMES, canUpload, uploadLink, repoBase, copyButton, copyLine,
  pageHead, loading, truncNote, card, kv, tbl, handleError, showError, icon, repoFlags, OSV_FORMATS, MERGE_FORMATS, sevBadge, osvLink,
} from "./util.js";
import { modal, dropdown } from "./shell.js";
import { deleteDialog } from "./repoform.js";
import { t } from "./i18n.js";

let uidN = 0;
const uid = (p) => p + "-" + (++uidN);
const blue = (text) => h("span", { class: "badge blue" }, text);
const full = (b) => { b.classList.remove("small"); return b; }; // a full-size button

// ---- repository list -------------------------------------------------------------

// viewRepos: #browse/browse — the concept table with text, format and type filters.
// With admin it is the settings list (#admin/repository/repositories): names
// open the settings form, and the head offers "Create repository".
export async function viewRepos(view, admin) {
  const isLive = alive();
  const data = await api("repositories");
  if (!isLive()) return;
  const repos = data.repositories || [];
  state.repos = repos;
  const q = h("input", { id: "repo-filter", type: "search", placeholder: t("repos.filter"), autocomplete: "off" });
  const fmtSel = h("select", { id: "repo-format" }, h("option", { value: "" }, t("repos.allFormats")),
    FORMATS.filter((f) => repos.some((r) => r.format === f)).map((f) => h("option", { value: f }, FORMAT_NAMES[f])));
  const typeSel = h("select", { id: "repo-type" }, h("option", { value: "" }, t("repos.allTypes")),
    ["hosted", "proxy", "group"].filter((ty) => repos.some((r) => r.type === ty)).map((ty) => h("option", { value: ty }, ty)));
  const count = h("span", { class: "end", role: "status" });
  const rows = repos.map((r) => {
    const open = admin ? adminRepoLink(r.name) : browseLink(r.name);
    const more = h("button", { type: "button", class: "btn small ghost", "aria-label": t("repos.actionsFor", { name: r.name }), title: t("col.actions") }, "…");
    const menu = dropdown(more, () => {
      const copy = copyButton(r.url, null, t("repos.copyUrlFor", { name: r.name }), t("repos.copyUrl"));
      copy.className = "menu-item";
      copy.setAttribute("role", "menuitem");
      return [
        h("a", { class: "menu-item", role: "menuitem", href: browseLink(r.name) }, t("repos.browse")), copy,
        admin ? h("button", { type: "button", class: "menu-item", role: "menuitem", onclick: () => deleteDialog(r.name, isLive) }, t("common.delete")) : null,
      ];
    });
    const tr = h("tr", { class: "clickable", tabindex: 0, "aria-label": r.name,
      onclick: (ev) => { if (!ev.target.closest("a,button,.menu")) location.hash = open; },
      onkeydown: (ev) => {
        if (ev.target === ev.currentTarget && (ev.key === "Enter" || ev.key === " ")) { ev.preventDefault(); location.hash = open; }
      },
    },
      h("td", { class: "name" }, nameCell(r.format, h("a", { href: admin ? adminRepoLink(r.name) : browseLink(r.name) }, h("strong", null, r.name)), FORMAT_NAMES[r.format] || r.format)),
      h("td", null, typeBadge(r.type)),
      admin ? h("td", null, r.type === "group" ? "—" : r.blobStore || "default") : null,
      h("td", null, onlineBadge(r.online), repoFlags(r).map((b) => [" ", b])),
      h("td", { class: "num" }, r.type === "group" ? "—" : fmtNum(r.assets)),
      h("td", { class: "num" }, r.type === "group" ? "—" : fmtBytes(r.bytes)),
      h("td", { class: "act" }, menu));
    tr.dataset.name = r.name.toLowerCase();
    tr.dataset.format = r.format;
    tr.dataset.type = r.type;
    return tr;
  });
  const none = h("div", { class: "empty", hidden: true });
  const apply = () => {
    const s = q.value.trim().toLowerCase();
    let shown = 0;
    for (const tr of rows) {
      tr.hidden = !(!s || tr.dataset.name.includes(s)) || (fmtSel.value && tr.dataset.format !== fmtSel.value) || (typeSel.value && tr.dataset.type !== typeSel.value);
      if (!tr.hidden) shown++;
    }
    count.textContent = t("repos.count", { n: fmtNum(shown) });
    none.textContent = t("repos.noMatch");
    none.hidden = shown > 0 || !rows.length;
  };
  q.addEventListener("input", apply);
  fmtSel.addEventListener("change", apply);
  typeSel.addEventListener("change", apply);
  const up = admin ? h("a", { class: "btn primary", href: adminRepoLink("create") }, "＋ ", t("rf.create"))
    : repos.some(canUpload) ? h("a", { class: "btn primary", href: uploadLink() }, icon("upload"), t("nav.upload")) : null;
  put(view,
    pageHead(admin ? t("nav.repositories") : t("nav.browse"), h("p", null, admin ? t("repos.adminSub") : t("repos.sub")),
      up ? h("div", { class: "actions" }, up) : null, { eyebrow: admin ? t("rf.eyebrow") : t("repos.eyebrow") }),
    h("section", { class: "card" },
      h("header", { class: "card-head toolbar" },
        h("label", { for: "repo-filter", class: "sr-only" }, t("repos.filter")), q,
        h("label", { for: "repo-format", class: "sr-only" }, t("col.format")), fmtSel,
        h("label", { for: "repo-type", class: "sr-only" }, t("col.type")), typeSel, count,
        h("p", { class: "toolbar-note" }, t("repos.typesNote"), admin ? [" ", t("repos.liveNote")] : null)),
      tbl([t("col.repo"), t("col.type"), admin ? t("col.blobStore") : null, t("col.status"), { t: t("col.files"), cls: "num" }, { t: t("col.size"), cls: "num" }, { t: t("col.actions"), cls: "act" }].filter(Boolean),
        rows, state.me.anonymous ? t("repo.noneAnon") : t("repo.none")),
      none));
  apply();
}

// ---- component derivation (Decision 3, mirrored from components.go) ------------

const PY_EXTS = [".whl", ".tar.gz", ".tar.bz2", ".zip", ".egg"];
const normPy = (s) => s.toLowerCase().replace(/[-_.]+/g, "-");
const pyExt = (f) => PY_EXTS.find((e) => f.endsWith(e) && f.length > e.length);

// SBT_PLUGIN_DIR is component.SbtPluginDir: the artifact directory of an sbt
// plugin carries a cross suffix (_2.12_1.0) that the file names of sbt's
// legacy layout leave out, so those files belong to the same component.
const SBT_PLUGIN_DIR = /^(.+)_\d+(?:\.\d+)*_\d+(?:\.\d+)*$/;

// mavenFileVersion is component.mavenFileVersion: the version of file in the
// directory dirVersion, or null. As in Nexus, each timestamped build of a
// SNAPSHOT is a component of its own (1.0-20261014.120000-3); non-unique
// X-SNAPSHOT files form X-SNAPSHOT.
function mavenFileVersion(file, name, dirVersion) {
  const boundary = (rest) => rest === "" || rest[0] === "-" || rest[0] === ".";
  let pre = name + "-" + dirVersion;
  if (file.startsWith(pre) && boundary(file.slice(pre.length))) return dirVersion;
  if (!dirVersion.endsWith("-SNAPSHOT")) return null;
  const base = dirVersion.slice(0, -9);
  pre = name + "-" + base + "-";
  if (!file.startsWith(pre)) return null;
  const m = /^[0-9]{8}[.][0-9]+-[0-9]+/.exec(file.slice(pre.length));
  return m && boundary(file.slice(pre.length + m[0].length)) ? base + "-" + m[0] : null;
}
// mavenBaseVersion is component.MavenBaseVersion: X-SNAPSHOT for a build, else the version.
export function mavenBaseVersion(v) {
  const m = /-[0-9]{8}[.][0-9]+-[0-9]+$/.exec(v);
  return m && m.index > 0 ? v.slice(0, m.index) + "-SNAPSHOT" : v;
}

function pyVersion(project, file) {
  const ext = pyExt(file) || "";
  const base = file.slice(0, file.length - ext.length);
  for (let i = 0; i < base.length - 1; i++) {
    if (base[i] === "-" && base[i + 1] >= "0" && base[i + 1] <= "9" && normPy(base.slice(0, i)) === project) {
      const v = base.slice(i + 1);
      return ext === ".whl" ? v.split("-")[0] : v;
    }
  }
  const f = base.split("-");
  return ext === ".whl" && f.length >= 2 && f[1] ? f[1] : file;
}

// unbang reverses Go's case-encoding ("!b" is "B"); text that is not
// validly encoded is kept as is. bang is the encoding itself.
function unbang(s) {
  if (/[A-Z]/.test(s)) return s;
  const r = s.replace(/!([a-z])/g, (_, ch) => ch.toUpperCase());
  return r.includes("!") ? s : r;
}
const bang = (s) => s.replace(/[A-Z]/g, (ch) => "!" + ch.toLowerCase());

// deriveComp maps a stored file path to its component {group, name,
// version}, or null when the file is not part of one.
export function deriveComp(format, p) {
  const segs = p.split("/"), n = segs.length, file = segs[n - 1];
  const c = (group, name, version) => ({ group, name, version });
  switch (format) {
    case "maven": {
      if (n < 4 || file.startsWith("maven-metadata.xml")) return null;
      const name = segs[n - 3], dirVersion = segs[n - 2], g = segs.slice(0, n - 3);
      const sbt = SBT_PLUGIN_DIR.exec(name);
      const version = name && dirVersion ? mavenFileVersion(file, name, dirVersion) || (sbt && mavenFileVersion(file, sbt[1], dirVersion)) : null;
      if (!version || g.some((x) => !x)) return null;
      return c(g.join("."), name, version);
    }
    case "npm": {
      const i = p.indexOf("/-/");
      if (i <= 0) return null;
      const pkg = p.slice(0, i), f = p.slice(i + 3);
      if (f.includes("/")) return null;
      let group = "", name = pkg;
      if (pkg.startsWith("@")) {
        const j = pkg.indexOf("/");
        if (j < 0) return null;
        group = pkg.slice(0, j);
        name = pkg.slice(j + 1);
        if (!name || name.includes("/")) return null;
      } else if (pkg.includes("/")) return null;
      if (!f.startsWith(name + "-") || !f.endsWith(".tgz")) return null;
      const v = f.slice(name.length + 1, -4);
      return v ? c(group, name, v) : null;
    }
    case "go": {
      const i = p.indexOf("/@v/");
      if (i <= 0) return null;
      const m = /^([^/]+)\.(zip|mod|info)$/.exec(p.slice(i + 4));
      return m ? c("", unbang(p.slice(0, i)), unbang(m[1])) : null;
    }
    case "pypi":
      if (segs[0] !== "packages" || (n !== 3 && n !== 4) || !pyExt(file)) return null;
      return c("", segs[1], pyVersion(normPy(segs[1]), file));
    case "cargo": {
      const m = n === 3 && segs[0] === "crates" ? /^(.+)\.crate$/.exec(file) : null;
      return m ? c("", segs[1], m[1]) : null;
    }
  }
  return null;
}

// xml escapes text placed in an XML snippet so the snippet stays valid XML.
const XML_ESC = { "&": "&amp;", "<": "&lt;", ">": "&gt;", "\"": "&quot;", "'": "&apos;" };
const xml = (v) => String(v).replace(/[&<>"']/g, (ch) => XML_ESC[ch]);

const coord = (c) => (c.group ? c.group + ":" : "") + c.name + ":" + c.version;
const baseName = (p) => p.slice(p.lastIndexOf("/") + 1);
// absURL is the client-facing URL of a stored file.
const absURL = (r, p) => (r.url || location.origin + repoBase(r)) + encPath(p);
const sameOrigin = (r, p) => repoBase(r) + encPath(p);

// ---- detail building blocks -------------------------------------------------------

// tabs renders WAI-ARIA tabs in the concept's subtab style; each entry is
// [label, render], render returning the panel's nodes when it is picked.
export function tabs(list) {
  list = list.filter(Boolean); // a null entry is a tab this format does not have
  const panel = h("div", { role: "tabpanel", class: "tabpanel" });
  const btns = list.map(([label]) => h("button", { type: "button", class: "subtab", role: "tab", id: uid("tab"), "aria-selected": "false", tabindex: "-1" }, label));
  const pick = (i, focus) => {
    btns.forEach((b, j) => { b.setAttribute("aria-selected", String(i === j)); b.tabIndex = i === j ? 0 : -1; });
    panel.setAttribute("aria-labelledby", btns[i].id);
    put(panel, list[i][1]());
    if (focus) btns[i].focus();
  };
  btns.forEach((b, i) => b.addEventListener("click", () => pick(i)));
  const bar = h("div", { class: "subtabs", role: "tablist" }, btns);
  bar.addEventListener("keydown", (ev) => {
    const i = btns.indexOf(document.activeElement);
    if (i < 0) return;
    const to = { ArrowRight: (i + 1) % btns.length, ArrowLeft: (i + btns.length - 1) % btns.length, Home: 0, End: btns.length - 1 }[ev.key];
    if (to === undefined) return;
    ev.preventDefault();
    pick(to, true);
  });
  pick(0);
  return [bar, panel];
}
const once = (fn) => { let v = null; return () => v || (v = fn()); };

function hero(format, title, badge, sub) {
  return h("div", { class: "componenthero" }, fmtTile(format),
    h("div", { class: "hero-text" }, h("h2", { tabindex: "-1" }, title, badge ? [" ", badge] : null), sub ? h("p", null, sub) : null));
}

function usageTools(format, c) {
  const full = c.group ? c.group + "/" + c.name : c.name;
  switch (format) {
    case "maven": return [
      ["Apache Maven", "<dependency>\n  <groupId>" + xml(c.group) + "</groupId>\n  <artifactId>" + xml(c.name) + "</artifactId>\n  <version>" + xml(c.version) + "</version>\n</dependency>"],
      ["Gradle", "implementation '" + c.group + ":" + c.name + ":" + c.version + "'"]];
    case "npm": return [["npm", "npm install " + full + "@" + c.version]];
    case "pypi": return [["pip", "pip install " + c.name + "==" + c.version]];
    case "go": return [["Go", "go get " + c.name + "@" + c.version]];
    case "cargo": return [["Cargo", "cargo add " + c.name + "@" + c.version + " --registry commandcenter"]];
    case "conan": return [["Conan", "conan install --requires=" + c.name + "/" + String(c.version).split("#")[0] + (c.group ? "@" + c.group : "") + " -r commandcenter"]];
    case "r": return [["R", 'install.packages("' + c.name + '")']];
    case "swift": return [["Package.swift", '.package(id: "' + c.name + '", exact: "' + c.version + '")']];
    case "cocoapods": return [["Podfile", "pod '" + c.name + "', '" + c.version + "'"]];
    case "huggingface": return [["hf download", "hf download " + c.name + (c.group ? " --repo-type " + c.group.replace(/s$/, "") : "") + " --revision " + c.version]];
  }
  return [];
}

// usageBlock is the concept's code block with a tool picker and copy.
function usageBlock(format, c) {
  const tools = c ? usageTools(format, c) : [];
  if (!tools.length) return null;
  const id = uid("tool");
  const sel = tools.length > 1 ? h("select", { id, class: "tool-sel", "aria-label": t("usage.tool") }, tools.map(([name], i) => h("option", { value: String(i) }, name))) : null;
  const code = h("pre", { class: "code" });
  const slot = h("span");
  const show = () => {
    const text = tools[sel ? Number(sel.value) || 0 : 0][1];
    code.textContent = text;
    put(slot, copyButton(text, code, t("usage.copy")));
  };
  if (sel) sel.addEventListener("change", show);
  show();
  return h("div", { class: "usage" },
    h("div", { class: "codebar" }, h("span", null, t("usage.title"), sel ? null : " · " + tools[0][0]), h("span", { class: "actions" }, sel, slot)), code);
}

// Deleting needs the delete privilege on a hosted repository (canDelete).
// Maven deletes file by file through the repository; the other formats delete
// a whole version on the server (versionDelete), as their clients cannot.
const canDelete = (r) => r.type === "hosted" && !!r.canDelete;

async function deletePaths(r, paths) {
  for (const p of paths) {
    let res;
    try {
      res = await fetch(repoBase(r) + encPath(p), { method: "DELETE", credentials: "same-origin", headers: { "X-Command-Center-UI": "1" } });
    } catch (e) {
      throw new APIError(0, t("del.connect"));
    }
    if (!res.ok && res.status !== 404) {
      let msg = "";
      try { msg = (await res.text()).slice(0, 300); } catch (e) { /* ignore */ }
      throw new APIError(res.status, t("del.failed", { status: res.status, msg }));
    }
  }
}

// versionDelete is the "Delete component" button of a format whose versions
// are deleted whole: every file of c goes, also those a listing left out.
const versionDelete = (r, c, refresh) => deleteButton(t("del.component"), async () => ({
  text: t("del.versionText", { coord: coord(c) }),
  del: () => api(apiRepo(r.name, "/components?" + new URLSearchParams({ group: c.group || "", name: c.name, version: c.version })), { method: "DELETE" }),
}), refresh);

export function confirmDelete(text, title, yesLabel) {
  return new Promise((resolve) => {
    let ok = false;
    const no = h("button", { type: "button", class: "btn", autofocus: true }, t("common.cancel"));
    const yes = h("button", { type: "button", class: "btn danger" }, yesLabel || t("common.delete"));
    const m = modal(title || t("del.title"), h("p", { class: "confirm-text" }, text), [no, yes],
      { cls: "dlg-small", onClose: () => resolve(ok) });
    no.addEventListener("click", m.close);
    yes.addEventListener("click", () => { ok = true; m.close(); });
  });
}

// deleteButton deletes after confirmation, then refreshes. prepare() runs
// first and returns {text, del}: the confirmation text and the delete action.
// If it throws, the error is shown; one with blocked set also disables the
// button for good, with the message as its tooltip. blocked, when set,
// disables the button from the start and explains why. After a successful
// delete the button stays disabled even when the refresh fails.
function deleteButton(label, prepare, refresh, blocked) {
  const b = h("button", { type: "button", class: "btn danger", disabled: !!blocked, title: blocked || null }, label);
  b.addEventListener("click", async () => {
    let plan;
    b.disabled = true;
    try {
      plan = await prepare();
    } catch (e) {
      if (e && e.blocked) b.title = e.message;
      else b.disabled = false;
      handleError(e);
      return;
    }
    b.disabled = false;
    if (!(await confirmDelete(plan.text))) return;
    b.disabled = true;
    try {
      await plan.del();
    } catch (e) {
      b.disabled = false;
      handleError(e);
      return;
    }
    try {
      await refresh();
    } catch (e) {
      showError(t("del.refreshFailed", { msg: (e && e.message) || e }));
    }
  });
  return [b, blocked ? h("small", { class: "muted" }, blocked) : null];
}

const repoLink = (name) => h("a", { href: browseLink(name) }, name);

// pathLink links a repository path; a plain click is handled in place by
// handle (the tree reveals it, search opens the asset).
function pathLink(href, text, handle) {
  return h("a", {
    href,
    onclick: handle ? (ev) => {
      if (ev.ctrlKey || ev.metaKey || ev.shiftKey || ev.button) return;
      ev.preventDefault();
      handle();
    } : null,
  }, text);
}
const assetLink = (path, opts) => pathLink(opts.assetHref(path), baseName(path), () => opts.onAsset(path));

// mainAsset is the file a component's download URL points at: the first one
// that is not metadata, a checksum or a signature.
const mainAsset = (assets) => assets.find((a) => !/\.(pom|mod|info|sha1|sha256|sha512|md5|asc)$/.test(a.path)) || assets[0];

// versionList loads the versions of c's package, newest first where the
// server sorts them: [{version, created, yanked, path}] and truncated.
async function versionList(r, c) {
  const pkgVersions = async (name) => {
    const d = await api(apiRepo(r.name, "/packages/" + encPath(name)));
    return { list: d.versions || [], truncated: !!d.truncated };
  };
  const listDir = async (dir) => {
    const d = await api(apiRepo(r.name, "/browse?path=" + enc(dir)));
    return { entries: d.entries || [], truncated: !!d.truncated };
  };
  switch (r.format) {
    case "docker":
    case "helm":
    case "nuget":
    case "rubygems":
    case "composer":
    case "yum": return pkgVersions(c.name);
    case "r": return pkgVersions((c.group ? c.group + "/" : "") + c.name); // the package name is directory-qualified
    case "swift": { // c.name is scope.name; the archive is <scope>/<name>/<version>/source-archive.zip
      const d = await pkgVersions(c.name);
      return { truncated: d.truncated, list: d.list.map((v) => Object.assign({}, v, { path: c.name.replace(".", "/") + "/" + v.version + "/source-archive.zip" })) };
    }
    case "maven": {
      const dir = (c.group ? c.group.split(".").join("/") + "/" : "") + c.name + "/";
      const d = await listDir(dir);
      return { truncated: d.truncated, list: d.entries.filter((e) => e.dir).map((e) => ({ version: e.name, path: dir + e.name })).reverse() };
    }
    case "npm": {
      const name = c.group ? c.group + "/" + c.name : c.name;
      const d = await pkgVersions(name);
      return { truncated: d.truncated, list: d.list.map((v) => Object.assign({}, v, { path: name + "/-/" + v.version })) };
    }
    case "cargo": { // c.name is the published spelling; stored paths are lowercase
      const d = await pkgVersions(c.name);
      return { truncated: d.truncated, list: d.list.map((v) => Object.assign({}, v, { path: "crates/" + c.name.toLowerCase() + "/" + v.version + ".crate" })) };
    }
    case "pypi": { // the rows are files: one version per wheel/sdist group
      const d = await pkgVersions(c.name);
      const by = new Map();
      for (const f of d.list) {
        const v = pyVersion(normPy(c.name), f.version);
        if (!by.has(v)) by.set(v, { version: v, created: f.created, yanked: f.yanked, path: "packages/" + c.name + "/" + f.version });
      }
      return { truncated: d.truncated, list: [...by.values()] };
    }
    case "go": {
      const dir = bang(c.name) + "/@v/";
      const d = await listDir(dir);
      const by = new Map();
      for (const e of d.entries) {
        const x = e.dir ? null : deriveComp("go", dir + e.name);
        if (!x) continue;
        const cur = by.get(x.version);
        if (!cur || (e.lastModified || "") > (cur.created || "")) by.set(x.version, { version: x.version, created: e.lastModified, path: dir + x.version });
      }
      return { truncated: d.truncated, list: [...by.values()].sort((a, b) => (b.created || "").localeCompare(a.created || "")) };
    }
  }
  return { list: [], truncated: false };
}

function versionsBox(r, c, opts) {
  const box = h("div", null, loading());
  versionList(r, c).then((d) => {
    put(box, tbl([t("col.version"), t("col.updated"), { t: h("span", { class: "sr-only" }, t("col.open")), cls: "act" }],
      d.list.map((v) => h("tr", null,
        h("td", null, v.version === c.version || (r.format === "maven" && v.version === mavenBaseVersion(c.version)) ? [blue(v.version), " ", h("small", { class: "muted" }, t("comp.current"))] : v.version,
          v.yanked ? [" ", h("span", { class: "badge amber" }, t("comp.yanked"))] : null),
        h("td", { class: "nowrap" }, v.created ? fmtDate(v.created) : "—"),
        h("td", { class: "act" }, pathLink(browseLink(r.name, v.path), t("comp.view"), opts.onPath ? () => opts.onPath(v.path) : null)))),
      t("comp.noVersions")), d.truncated ? truncNote(t("comp.versionsTruncated")) : null);
  }, (e) => {
    put(box, h("div", { class: "empty" }, e && e.status === 404 ? t("comp.noVersions") : t("detail.loadFailed")));
    if (!e || e.status !== 404) handleError(e);
  });
  return box;
}

function metadataBox(r, c) {
  const box = h("div", null, loading());
  const query = new URLSearchParams({ group: c.group || "", name: c.name, version: c.version });
  api(apiRepo(r.name, "/components/metadata?" + query)).then((d) => {
    if (!d.collected) {
      put(box, h("div", { class: "empty" }, t("meta.notCollected")));
      return;
    }
    const fields = [
      [t("col.format"), d.format],
      [t("meta.description"), d.description],
      [t("meta.license"), d.license],
      [t("meta.homepage"), d.homepage],
      [t("meta.repositoryUrl"), d.repositoryUrl],
    ];
    put(box,
      tbl([t("meta.field"), t("meta.value")], fields.map(([label, value]) =>
        h("tr", null, h("th", { scope: "row" }, label), h("td", null, value || "—")))),
      h("h3", null, t("meta.dependencies")),
      h("p", { class: "muted" }, t("meta.declaredOnly")),
      tbl([t("meta.scope"), t("comp.group"), t("col.name"), t("meta.requirement"), t("meta.optional")],
        (d.dependencies || []).map((dep) => h("tr", null,
          h("td", null, dep.scope),
          h("td", null, dep.group || "—"),
          h("td", null, h("a", { href: searchLink("generic", { repo: r.name, format: d.format, group: dep.group || "", name: dep.name }) }, dep.name)),
          h("td", null, dep.requirement),
          h("td", null, dep.optional ? t("meta.yes") : t("meta.no")))),
        t("meta.noDependencies")));
  }, (e) => {
    put(box, h("div", { class: "empty" }, e && e.status === 404 ? t("meta.none") : t("detail.loadFailed")));
    if (!e || e.status !== 404) handleError(e);
  });
  return box;
}

// vulnBox lists the OSV advisories of one component version (malicious first,
// then by severity, as the server sorts them).
function vulnBox(r, c) {
  const box = h("div", null, loading());
  const q = new URLSearchParams({ group: c.group || "", name: c.name, version: c.version });
  api(apiRepo(r.name, "/components/vulnerabilities?" + q)).then((d) => {
    if (d.status === "disabled") { put(box, h("div", { class: "notice" }, t("vul.disabled"))); return; }
    if (d.status === "not-covered" || !d.covered) { put(box, h("div", { class: "notice" }, t("vul.notCovered"))); return; }
    const list = d.vulnerabilities || [];
    put(box,
      d.status === "unknown" ? h("div", { class: "notice amber" }, t("vul.unknown")) : null,
      h("p", { class: "tiny muted" }, t("vul.ecosystem", { eco: d.ecosystem, n: fmtNum(list.length) })),
      tbl([t("vul.id"), t("vul.severity"), { t: t("vul.score"), cls: "num" }, t("vul.summary"), t("vul.fixedIn")], list.map((v) => h("tr", null,
        h("td", { class: "nowrap" }, osvLink(v.id), (v.aliases || []).length ? h("div", { class: "tiny muted" }, v.aliases.join(", ")) : null),
        h("td", { class: "nowrap" }, v.malicious ? [h("span", { class: "badge red" }, t("vul.malicious")), " "] : null, sevBadge(v.severity)),
        h("td", { class: "num" }, typeof v.score === "number" ? v.score.toFixed(1) : "—"),
        h("td", null, v.summary || "—"),
        h("td", null, (v.fixedIn || []).length ? v.fixedIn.join(", ") : "—"))),
      d.status === "ok" ? t("vul.none") : t("vul.unknownNone")));
  }, (e) => {
    put(box, h("div", { class: "empty" }, e && e.status === 404 ? t("route.notFound") : t("detail.loadFailed")));
    if (!e || e.status !== 404) handleError(e);
  });
  return box;
}

const tagBadges = (tags) => (tags || []).map((tg) => [" ", h("span", { class: "badge purple", title: t("tag.badge") }, tg)]);

// componentView renders a component in the concept's layout: a hero, tabs
// (overview, metadata, assets, versions), then resource status and actions. assets are
// {path, size, lastModified}; opts gives assetHref, onAsset, onPath (to open
// a version in place), (to allow deletion) onDeleted, and for Maven, which
// deletes file by file, incomplete: a reason the asset list may be partial,
// which blocks "Delete component" so it never deletes only some of the files,
// and fresh: an async function that returns the component's current complete
// asset list, used instead of assets when deleting (it may throw an error
// with blocked set).
export function componentView(r, c, assets, opts) {
  const total = assets.reduce((n, a) => n + (Number(a.size) || 0), 0);
  const updated = c.lastUpdated || assets.reduce((m, a) => (a.lastModified && a.lastModified > m ? a.lastModified : m), "");
  const del = !canDelete(r) || !opts.onDeleted ? null
    : r.format !== "maven" ? versionDelete(r, c, opts.onDeleted)
      : deleteButton(t("del.component"), async () => {
        const list = opts.fresh ? await opts.fresh() : assets;
        return {
          text: t("del.componentText", { coord: coord(c), n: list.length }),
          del: () => deletePaths(r, list.map((a) => a.path)),
        };
      }, opts.onDeleted, opts.incomplete);
  const main = mainAsset(assets);
  // Downloads (plan 11 Decision 1): undefined when the listing did not carry them.
  const known = assets.filter((a) => a.downloads !== undefined);
  const downloads = known.reduce((n, a) => n + (Number(a.downloads) || 0), 0);
  const lastDl = known.reduce((m, a) => (a.lastDownloaded && a.lastDownloaded > m ? a.lastDownloaded : m), "");
  const assetRows = assets.map((a) => h("tr", null,
    h("td", { class: "name" }, h("span", { class: "row-ico" }, icon("file")), assetLink(a.path, opts)),
    h("td", { class: "num" }, fmtBytes(a.size)),
    h("td", { class: "nowrap" }, a.lastModified ? fmtDate(a.lastModified) : "—"),
    h("td", { class: "num", title: a.lastDownloaded ? t("comp.lastDownloaded") + ": " + fmtDate(a.lastDownloaded) : null }, a.downloads === undefined ? "—" : fmtNum(a.downloads)),
    h("td", { class: "act" }, h("a", { class: "btn small", href: sameOrigin(r, a.path), download: "" }, t("asset.download")))));
  const mainCard = h("section", { class: "card" },
    hero(r.format, c.name, [blue(c.version), tagBadges(c.tags)], [c.group || r.name, FORMAT_NAMES[r.format] || r.format, fmtBytes(total)].join(" · ")),
    h("div", { class: "card-body" }, tabs([
      [t("comp.overview"), () => [
        kv(t("comp.group"), c.group), kv(t("comp.name"), c.name), kv(t("col.version"), c.version),
        kv(t("col.repo"), repoLink(r.name)), kv(t("col.format"), fmtBadge(r.format)),
        kv(t("col.updated"), updated ? fmtDate(updated) : ""),
        known.length ? kv(t("comp.downloads"), fmtNum(downloads)) : null,
        known.length ? kv(t("comp.lastDownloaded"), lastDl ? fmtDate(lastDl) : t("comp.neverDownloaded")) : null,
        (c.tags || []).length ? kv(t("nav.tags"), h("span", null, tagBadges(c.tags))) : null,
        usageBlock(r.format, c)]],
      [t("meta.title"), once(() => metadataBox(r, c))],
      OSV_FORMATS.includes(r.format) ? [t("vul.tab"), once(() => vulnBox(r, c))] : null,
      [t("comp.assets", { n: assets.length }), () => tbl([t("col.file"), { t: t("col.bytes"), cls: "num" }, t("col.updated"), { t: t("comp.downloads"), cls: "num" }, { t: t("col.actions"), cls: "act" }], assetRows, t("comp.noAssets"))],
      [t("comp.versions"), once(() => versionsBox(r, c, opts))],
    ])));
  return h("div", { class: "two detail" }, mainCard,
    h("aside", { class: "stack" },
      card(t("comp.status"), t("comp.statusSub"), [
        kv(t("comp.stored"), h("span", { class: "badge green" }, r.type === "proxy" ? t("comp.cached") : t("comp.storedYes"))),
        kv(t("col.repo"), repoLink(r.name)), kv(t("col.format"), FORMAT_NAMES[r.format] || r.format),
        kv("Asset", t("comp.assetSum", { n: assets.length, size: fmtBytes(total) }))]),
      card(t("comp.actions"), t("comp.actionsSub"), h("div", { class: "stack" },
        main ? full(copyButton(absURL(r, main.path), null, t("comp.copyUrlOf", { name: baseName(main.path) }), t("comp.copyUrl"))) : null,
        del))));
}

// assetView loads an asset and renders its summary, usage, checksums and actions.
export async function assetView(r, path, opts) {
  const a = await api(apiRepo(r.name, "/asset?path=" + enc(path)));
  const c = deriveComp(r.format, a.path);
  // A cargo path holds the crate name lowercased; cargo add needs the
  // published spelling, which the asset API reads from the package rows or,
  // for a proxy, its cached index (QA L-20).
  if (c && a.crate) c.name = a.crate;
  const proxy = r.type === "proxy";
  let target = a.downloadUrl;
  try { target = new URL(a.downloadUrl, location.href).pathname; } catch (e) { /* use as is */ }
  // A file of another format is deleted with its whole version.
  const del = !canDelete(r) || !opts.onDeleted ? null
    : r.format !== "maven" ? (c ? versionDelete(r, c, opts.onDeleted) : null)
      : deleteButton(t("del.asset"), async () => ({ text: t("del.assetText", { path: a.path }), del: () => deletePaths(r, [a.path]) }), opts.onDeleted);
  const hash = (v) => (v ? h("code", { class: "hash" }, v) : "");
  return h("div", { class: "two detail" },
    h("section", { class: "card" },
      hero(r.format, baseName(a.path), null, [r.name, fmtBytes(a.size)].join(" · ")),
      h("div", { class: "card-body" },
        kv(t("col.repo"), repoLink(r.name)),
        kv(t("col.format"), fmtBadge(r.format)),
        c && c.group ? kv(t("comp.group"), c.group) : null,
        c ? kv(t("asset.component"), c.name + " " + c.version) : null,
        kv(t("asset.path"), copyLine(a.path, t("asset.copyPath"))),
        kv(t("asset.type"), a.contentType),
        kv(t("col.bytes"), fmtBytes(a.size) + " (" + t("asset.bytes", { n: fmtNum(a.size) }) + ")"),
        kv(t("asset.created"), fmtDate(a.created)),
        kv(t("asset.modified"), fmtDate(a.lastModified)),
        kv(t("comp.downloads"), fmtNum(a.downloads)),
        kv(t("comp.lastDownloaded"), a.lastDownloaded ? fmtDate(a.lastDownloaded) : t("comp.neverDownloaded")),
        proxy ? kv(t("asset.checked"), fmtDate(a.checked)) : null,
        usageBlock(r.format, c))),
    h("aside", { class: "stack" },
      card(t("comp.actions"), null, h("div", { class: "stack" },
        a.canDownload === false ? null : h("a", { class: "btn primary", href: target, download: "" }, t("asset.download")),
        full(copyButton(absURL(r, a.path), null, t("comp.copyUrlOf", { name: baseName(a.path) }), t("comp.copyUrl"))),
        del)),
      card(t("asset.checksums"), null, [kv("SHA-1", hash(a.sha1)), kv("SHA-256", hash(a.sha256)), kv("SHA-512", hash(a.sha512)), kv("MD5", hash(a.md5))])));
}

// ---- repository setup (client configuration, from docs/guide.md) -------------

const LOCAL_HOSTS = ["localhost", "127.0.0.1", "::1", "[::1]"];

function setupSnippets(r) {
  const url = r.url, base = url.replace(/\/$/, "");
  let host = "", authority = ""; // authority is host:port: what credentials are keyed by
  try { const u = new URL(url); host = u.hostname; authority = u.host; } catch (e) { /* keep empty */ }
  const local = LOCAL_HOSTS.includes(host);
  const plain = url.startsWith("http:");
  const hosted = r.type === "hosted", writable = hosted || !!r.writeMember;
  const pw = "<" + t("setup.password") + ">", tok = "<" + t("setup.token") + ">";
  const readAuth = "# " + t("setup.readAuth");
  const withUser = url.replace("://", "://ci:" + pw + "@");
  const cred = "<server><id>commandcenter</id><username>ci</username><password>" + t("setup.password") + "</password></server>";
  switch (r.format) {
    case "docker": return dockerSnippets(r);
    case "helm": return helmSnippets(r);
    case "maven": {
      // The mirror alone leaves Maven's "central" with snapshots off, so no
      // SNAPSHOT dependency is ever requested; the profile turns them on for
      // "central", which the mirror then sends here (QA M-17).
      const central = (tag) => "<" + tag + "><id>central</id><url>http://central</url>\n          <releases><enabled>true</enabled></releases>\n          <snapshots><enabled>true</enabled></snapshots></" + tag + ">";
      return hosted
        ? [["pom.xml — distributionManagement", "<distributionManagement>\n  <repository>\n    <id>commandcenter</id>\n    <url>" + xml(url) + "</url>\n  </repository>\n</distributionManagement>"],
          ["~/.m2/settings.xml", "<settings>\n  <servers>\n    " + cred + "\n  </servers>\n</settings>"]]
        : [["~/.m2/settings.xml — mirror", "<settings>\n  <servers>\n    " + cred + "\n  </servers>\n  <mirrors>\n    <mirror><id>commandcenter</id><mirrorOf>*</mirrorOf>\n      <url>" + xml(url) + "</url></mirror>\n  </mirrors>\n" +
          "  <profiles>\n    <profile>\n      <id>commandcenter</id>\n      <repositories>\n        " + central("repository") + "\n      </repositories>\n" +
          "      <pluginRepositories>\n        " + central("pluginRepository") + "\n      </pluginRepositories>\n    </profile>\n  </profiles>\n" +
          "  <activeProfiles>\n    <activeProfile>commandcenter</activeProfile>\n  </activeProfiles>\n</settings>"]];
    }
    case "npm": {
      const out = [["~/.npmrc", "registry=" + url], ["npm login", "npm login --registry " + url]];
      if (writable) out.push(["npm publish", "npm publish --registry " + url]);
      out.push([".yarnrc.yml — yarn 4", 'npmRegistryServer: "' + url + '"\n' + (plain ? 'unsafeHttpWhitelist: ["' + host + '"]\n' : "") + "# " + t("setup.yarnAge") + '\nnpmPreapprovedPackages: ["@acme/*"]']);
      return out;
    }
    case "pypi": {
      const out = [["pip.conf", "[global]\nindex-url = " + url + "simple/" + (plain && !local ? "\ntrusted-host = " + host : "") + "\n" + readAuth + ": index-url = " + withUser + "simple/"]];
      if (writable) out.push(["twine", "twine upload --repository-url " + url + " -u ci dist/*"]);
      return out;
    }
    case "go": {
      const out = [["GOPROXY", "go env -w GOPROXY=" + base + "\ngo env -w GONOSUMDB=example.com\n# " + t("setup.goSum")],
        ["~/.netrc", "# " + t("setup.netrcNote") + "\nmachine " + host + " login ci password " + pw]];
      if (writable) out.push(["upload", "curl -u ci -X PUT --data-binary @go.mod " + url + "<module>/@v/<version>.mod\ncurl -u ci -X PUT --data-binary @<module>.zip " + url + "<module>/@v/<version>.zip"]);
      return out;
    }
    case "cargo": {
      const out = [["~/.cargo/config.toml", "[registries.commandcenter]\nindex = \"sparse+" + url + "\"" + (hosted ? "" : "\n\n[source.crates-io]\nreplace-with = \"commandcenter\"")],
        ["cargo login", readAuth + " (cargo 1.74+): " + t("setup.token") + "\ncargo login --registry commandcenter"]];
      if (writable) out.push(["cargo publish", "cargo publish --registry commandcenter"]);
      return out;
    }
    case "nuget": {
      const idx = url + "index.json", insecure = plain ? " --allow-insecure-connections" : "";
      const out = [["dotnet nuget add source", "# -u/-p: " + t("setup.readAuth") + "\ndotnet nuget add source " + idx + " -n commandcenter" + insecure + " \\\n  -u ci -p " + pw + " --store-password-in-clear-text"]];
      if (writable) out.push(["dotnet nuget push", "dotnet nuget push <package>.nupkg -s " + idx + " -k " + tok + insecure]);
      return out;
    }
    case "apt": {
      const dist = r.distribution || "<suite>", comp = r.component || "<component>", key = "/etc/apt/keyrings/" + r.name + ".asc";
      const signed = [["public.key", "# " + t("setup.aptSigned") + "\nsudo install -d /etc/apt/keyrings\nsudo curl -fsSL " + url + "public.key -o " + key],
        ["sources.list", "deb [signed-by=" + key + "] " + base + " " + dist + " " + comp]];
      const unsigned = ["sources.list", "# " + t("setup.aptTrusted") + "\ndeb [trusted=yes] " + base + " " + dist + " " + comp];
      // Whether a hosted repository has a key is shown to admins only, and a group answers with its members' key: the others get both ways.
      const out = r.type === "proxy" ? [["sources.list", "deb " + base + " " + dist + " " + comp]]
        : r.signingKeySet ? signed : hosted && state.me.admin ? [unsigned] : [...signed, unsigned];
      if (writable) out.push(["upload", "curl -u ci -T <package>_<version>_<arch>.deb " + url + "pool/<package>_<version>_<arch>.deb"]);
      return out;
    }
    case "yum": {
      const path = hosted ? (r.depth > 0 ? "/<dir>" : "") : r.type === "proxy" ? "/<path on the mirror>" : "/<dir>";
      const out = [[r.name + ".repo", "[" + r.name + "]\nname=" + r.name + "\nbaseurl=" + base + path + "/\nenabled=1\n# " + t("setup.yumGpg") + "\ngpgcheck=1\ngpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-mine\n" + (hosted ? "# " + t("setup.yumRepomd") + "\n" : "") + "repo_gpgcheck=0"]];
      if (writable) out.push(["upload", "curl -u ci -T <name>-<version>-<release>.<arch>.rpm " + url + (r.depth > 0 ? "<dir>/" : "") + (hosted ? "\ncurl -u ci --upload-file comps.xml " + url + (r.depth > 0 ? "<dir>/" : "") + "repodata/comps.xml" : "")]);
      return out;
    }
    case "rubygems": {
      const out = [["gem sources", "gem sources --add " + url + "\ngem sources --remove https://rubygems.org/"],
        ["bundle config", "bundle config set --global mirror.https://rubygems.org " + url + "\n" + readAuth + "\nbundle config set --global " + url + " ci:" + pw]];
      if (writable) out.push(["gem push", "GEM_HOST_API_KEY=" + tok + " gem push <gem>.gem --host " + base + "\n# " + t("setup.gemSignin")]);
      return out;
    }
    case "conda": {
      const out = [["conda config", "conda config --add channels " + base], [".condarc", "channels:\n  - " + base], ["conda install", "conda install -c " + base + " <package>"]];
      if (writable) out.push(["upload", "curl -u ci --upload-file <name>-<version>-<build>.conda " + url + "<subdir>/"]);
      return out;
    }
    case "conan": {
      const out = [["conan remote add", "conan remote add commandcenter " + base + "\n# " + t("setup.conanLogin") + "\nconan remote login commandcenter ci -p " + pw],
        ["conan install", "conan install --requires=<package>/<version> -r commandcenter"]];
      if (writable) out.push(["conan upload", "conan upload \"<package>/*\" -r commandcenter --confirm"]);
      return out;
    }
    case "r": {
      const repo = r.name.replace(/[^A-Za-z0-9_.]/g, "_");
      const out = [[".Rprofile", "options(repos = c(" + repo + " = \"" + base + "\"))\n" + readAuth + ": options(repos = c(" + repo + " = \"" + withUser.replace(/\/$/, "") + "\"))"], ["install.packages", 'install.packages("<package>")']];
      if (writable) out.push(["upload", "curl -u ci -T <package>_<version>.tar.gz " + url + "src/contrib/\ncurl -u ci -T <package>_<version>.zip " + url + "bin/windows/contrib/<R.x>/\ncurl -u ci -T <package>_<version>.tgz " + url + "bin/macosx/<build>/contrib/<R.x>/"]);
      return out;
    }
    case "gitlfs":
      return [[".lfsconfig", "git config -f .lfsconfig lfs.url " + url + "info/lfs"], ["git config", "git config lfs.url " + url + "info/lfs"],
        ["git credential", "git config credential.helper store\nprintf 'protocol=" + (url.startsWith("https:") ? "https" : "http") + "\\nhost=" + authority + "\\nusername=ci\\npassword=" + tok + "\\n' | git credential approve"],
        ["git lfs push", "git lfs push origin <branch>\n# " + t("setup.lfsNote")]];
    case "p2":
      return [["Eclipse — Install New Software", "Help > Install New Software… > Add… > Location: " + url],
        ["Tycho — pom.xml", "<repository>\n  <id>commandcenter</id>\n  <url>" + xml(url) + "</url>\n  <layout>p2</layout>\n</repository>"],
        ["curl", "curl " + url + "p2.index"]];
    case "raw": {
      const out = [["curl", "curl -O " + url + "<path>/<file>"]];
      if (writable) out.push(["upload", "curl -u ci -T <file> " + url + "<path>/<file>"]);
      return out;
    }
    case "swift": {
      const out = [["swift package-registry set", "swift package-registry set " + base + (plain ? " --allow-insecure-http\n# " + t("setup.swiftHttp") : "")]];
      if (!plain) out.push(["swift package-registry login", "# " + t("setup.swiftCi") + "\nswift package-registry login " + base + "/login --username ci --password " + pw + " --no-confirm"]);
      out.push(["Package.swift", '.package(id: "<scope>.<name>", from: "1.0.0")']);
      if (writable && !plain) out.push(["swift package-registry publish", "# " + t("setup.swiftZip") + "\nswift package-registry publish <scope>.<name> <version> --url " + base]);
      return out;
    }
    case "cocoapods":
      return [["Podfile", "source '" + url + "'\n# " + t("setup.podsGitNote")],
        ["~/.netrc", "# " + t("setup.netrcNote") + "\nmachine " + host + " login ci password " + pw]];
    case "huggingface":
      return [["HF_ENDPOINT", "export HF_ENDPOINT=" + base + "\n# " + t("setup.hfTimeoutNote") + "\nexport HF_HUB_DOWNLOAD_TIMEOUT=600\nexport HF_HUB_ETAG_TIMEOUT=60"],
        ["HF_TOKEN", "# " + t("setup.hfTokenNote") + "\nexport HF_TOKEN=" + tok + "\n# " + t("setup.hfImplicit") + "\nexport HF_HUB_DISABLE_IMPLICIT_TOKEN=1"], ["hf download", "hf download <repo id>"]];
    case "terraform": {
      const out = [["~/.terraformrc", 'credentials "' + authority + '" {\n  token = "' + tok + '"\n}'],
        ["TF_TOKEN", "export TF_TOKEN_" + host.replace(/-/g, "__").replace(/\./g, "_") + "=" + tok],
        ["module", 'module "<name>" {\n  source  = "' + authority + '/<namespace>/<name>/<provider>"\n  version = "1.0.0"\n}'],
        ["required_providers", 'terraform {\n  required_providers {\n    <type> = {\n      source  = "' + authority + '/<namespace>/<type>"\n      version = "1.0.0"\n    }\n  }\n}'],
        ["~/.netrc", "# " + t("setup.tfNetrcNote") + "\nmachine " + host + " login ci password " + tok]];
      if (writable) {
        const auth = '-H "Authorization: Bearer $TOKEN"';
        out.push(["upload — module", "curl -fsS -X PUT " + auth + " --data-binary @<name>-<version>.tgz \\\n  " + url + "v1/modules/<namespace>/<name>/<provider>/<version>"],
          ["upload — provider", "B=" + url + "v1/providers/<namespace>/<type>/<version>\n" +
            ["_linux_amd64.zip $B/linux/amd64", "_SHA256SUMS $B/shasums", "_SHA256SUMS.sig $B/shasums.sig"].map((x) => "curl -fsS -X PUT " + auth + " --data-binary @terraform-provider-<type>_<version>" + x).join("\n")]);
      }
      return out;
    }
    case "composer": {
      const out = [["composer config", (plain ? "# " + t("setup.composerHttp") + "\ncomposer config -g secure-http false\n" : "") + "composer config repositories.commandcenter composer " + url +
        (hosted ? "" : "\n# " + t("setup.composerPackagist") + "\ncomposer config -g repo.packagist false") + "\n" + readAuth + "\ncomposer config -g http-basic." + authority + " ci " + pw]];
      if (writable) out.push(["upload", "curl -u ci:" + pw + " -T <package>.zip " + url + "packages/upload/<vendor>/<package>/<version>"]);
      return out;
    }
  }
  return [];
}

function setupCard(r) {
  const list = setupSnippets(r);
  if (!list.length) return null;
  // A raw hosted repository is also an S3 bucket while the S3 API is on.
  const s3 = r.format === "raw" && r.type === "hosted" && s3Endpoint();
  return card(t("setup.title"), t("setup.sub"), [r.format === "terraform" ? h("div", { class: "notice" }, t("setup.tfNote")) : null,
    s3 ? h("div", { class: "notice" }, t("setup.s3Bucket", { bucket: r.name, endpoint: s3 }), " ", h("a", { href: "#user/s3keys" }, t("nav.s3Keys"))) : null, list.map(([title, text]) => {
    const pre = h("pre", { class: "code" }, text);
    return h("div", { class: "snippet" }, h("div", { class: "codebar" }, h("span", null, title), copyButton(text, pre, t("setup.copy", { name: title }))), pre);
  })]);
}

// Docker references use the registry authority (including its port), without
// a scheme or /v2/. Image names may contain slashes; tags cannot contain ':'.
function dockerHost(r) {
  try { return new URL(r.url || location.origin, location.origin).host; }
  catch (e) { return location.host; }
}
const dockerPath = (name, tag) => name + (tag ? ":" + tag : "");
const dockerSize = (size) => size === undefined || size === null ? "—" : fmtBytes(size);
const dockerPlatforms = (v) => Array.isArray(v.platforms) && v.platforms.length ? v.platforms.join(", ") : "—";

function dockerSnippets(r, c) {
  const host = dockerHost(r);
  const image = c && c.name || "<image>";
  const tag = c && c.version || "<tag>";
  const local = image + ":" + tag;
  const ref = host + "/" + r.name + "/" + local;
  const insecure = (r.url || "").startsWith("http:") && !LOCAL_HOSTS.includes(host.replace(/:\d+$/, ""));
  const list = [["docker login", (insecure ? "# " + t("setup.dockerInsecure") + "\n" : "") + "docker login " + host], ["docker pull", "docker pull " + ref]];
  if (r.type === "hosted") list.push(["docker tag / push", "docker tag " + local + " " + ref + "\ndocker push " + ref]);
  return list;
}

function dockerUsage(r, c) {
  return dockerSnippets(r, c).map(([title, text]) => {
    const pre = h("pre", { class: "code" }, text);
    return h("div", { class: "snippet" },
      h("div", { class: "codebar" }, h("span", null, title), copyButton(text, pre, t("usage.copy"))), pre);
  });
}

function dockerTagCard(r, c, v) {
  const pull = dockerSnippets(r, c)[1][1];
  return h("section", { class: "card" },
    hero("docker", c.name, blue(c.version), r.name),
    h("div", { class: "card-body" }, tabs([
      [t("comp.overview"), () => [
        kv(t("docker.image"), c.name), kv(t("docker.tag"), c.version),
        kv(t("docker.digest"), v.digest || "—"), kv(t("col.size"), dockerSize(v.size)),
        kv(t("docker.platforms"), dockerPlatforms(v)), kv(t("docker.created"), fmtDate(v.created)),
        copyLine(pull, t("docker.copyPull"))]],
      [t("usage.title"), () => dockerUsage(r, c)],
    ])));
}

// Search and repository browsing share the package versions API and tag view.
export async function dockerTagView(r, c) {
  const d = await versionList(r, c);
  const v = d.list.find((x) => x.version === c.version);
  return [v ? null : h("div", { class: "notice amber" }, t("docker.tagUnavailable")),
    dockerTagCard(r, c, v || {}), d.truncated ? truncNote(t("docker.tagsTruncated")) : null];
}

async function viewDocker(view, r, path, head, isLive) {
  const out = h("div", null, loading());
  const colon = (path || "").lastIndexOf(":");
  const name = colon < 0 ? path : path.slice(0, colon);
  const tag = colon < 0 ? "" : path.slice(colon + 1);
  const crumbs = h("nav", { class: "crumbs", "aria-label": t("crumb.aria") },
    h("a", { href: browseLink(r.name) }, t("docker.images")),
    name ? [h("span", { class: "sep" }, "/"), h("a", { href: browseLink(r.name, name) }, name)] : null,
    tag ? [h("span", { class: "sep" }, "/"), h("span", { "aria-current": "page" }, tag)] : null);
  put(view, head, crumbs, out);
  try {
    let nodes;
    if (tag) {
      nodes = await dockerTagView(r, { name, version: tag });
    } else if (name) {
      const d = await versionList(r, { name });
      nodes = [card(t("docker.tags"), name, tbl([
        t("docker.tag"), t("docker.digest"), t("col.size"), t("docker.platforms"), t("docker.created"),
      ], d.list.map((v) => h("tr", null,
        h("td", null, h("a", { href: browseLink(r.name, dockerPath(name, v.version)) }, v.version || "—")),
        h("td", null, v.digest || "—"), h("td", { class: "num" }, dockerSize(v.size)),
        h("td", null, dockerPlatforms(v)), h("td", null, fmtDate(v.created)))), t("docker.noTags"))),
        d.truncated ? truncNote(t("docker.tagsTruncated")) : null];
    } else {
      const d = await api(apiRepo(r.name, "/packages"));
      const names = (d.packages || []).map((p) => typeof p === "string" ? p : p && p.name).filter(Boolean);
      const filter = h("input", { type: "search", "aria-label": t("docker.filter"), placeholder: t("docker.filter") });
      const rows = h("div");
      const render = () => put(rows, tbl([t("docker.image")],
        names.filter((n) => n.toLowerCase().includes(filter.value.trim().toLowerCase())).map((n) =>
          h("tr", null, h("td", null, h("a", { href: browseLink(r.name, n) }, n)))), t("docker.noImages")));
      filter.addEventListener("input", render);
      render();
      nodes = [card(t("docker.images"), null, [filter, rows]), d.truncated ? truncNote(t("docker.imagesTruncated")) : null];
    }
    if (!isLive()) return;
    put(out, nodes, !tag ? h("section", { class: "card" }, h("div", { class: "card-body" },
      tabs([[t("usage.title"), () => dockerUsage(r, name ? { name } : null)]]))) : null);
  } catch (e) {
    if (!isLive()) return;
    put(out, h("div", { class: "empty" }, t("detail.loadFailed")));
    handleError(e);
  }
}

// Helm uses the existing package and version APIs; Chart.yaml fields may
// arrive on a version or through the component metadata endpoint.
const shellArg = (value) => "'" + String(value).replace(/'/g, "'\\''") + "'";
function helmSnippets(r, name, version) {
  const out = [["helm repo add", "helm repo add commandcenter " + shellArg(r.url) + "\nhelm repo update"],
    ["helm install", "helm install my-release " + (name ? shellArg("commandcenter/" + name) : "commandcenter/<chart>") + (version ? " --version " + shellArg(version) : "")]];
  if (!name && (r.type === "hosted" || r.writeMember)) { // cm-push needs the repository's path
    out.push(["upload", "curl -u ci --upload-file <chart>-<version>.tgz " + shellArg(r.url) + "\n# " + t("setup.helmSigned") + "\nhelm cm-push <chart>-<version>.tgz commandcenter --context-path " + shellArg(repoBase(r).replace(/\/$/, "")) + " -u ci -p <" + t("setup.password") + ">"]);
  }
  return out;
}
function helmUsage(r, name, version) {
  return helmSnippets(r, name, version).map(([title, text]) => {
    const pre = h("pre", { class: "code" }, text);
    return h("div", { class: "snippet" }, h("div", { class: "codebar" }, h("span", null, title), copyButton(text, pre, t("usage.copy"))), pre);
  });
}
async function viewHelm(view, r, path, head, isLive) {
  const out = h("div", null, loading());
  const colon = path.lastIndexOf(":");
  const name = colon < 0 ? path : path.slice(0, colon), version = colon < 0 ? "" : path.slice(colon + 1);
  const link = (n, v) => browseLink(r.name, n + (v ? ":" + v : ""));
  const crumbs = h("nav", { class: "crumbs", "aria-label": t("crumb.aria") },
    h("a", { href: browseLink(r.name) }, t("helm.charts")),
    name ? [h("span", { class: "sep" }, "/"), h("a", { href: link(name) }, name)] : null,
    version ? [h("span", { class: "sep" }, "/"), h("span", { "aria-current": "page" }, version)] : null);
  put(view, head, crumbs, out);
  try {
    let nodes;
    if (!name) {
      const d = await api(apiRepo(r.name, "/packages"));
      const names = [...new Set((d.packages || []).map((p) => typeof p === "string" ? p : p && p.name).filter(Boolean))];
      nodes = [card(t("helm.charts"), null, tbl([t("col.name")], names.map((n) =>
        h("tr", null, h("td", null, h("a", { href: link(n) }, n)))), t("helm.noCharts"))),
        d.truncated ? truncNote(t("helm.truncated")) : null];
    } else {
      const d = await versionList(r, { name });
      if (version) {
        const v = d.list.find((v) => v.version === version);
        let meta = v || {};
        if (meta.description == null || meta.appVersion == null) {
          try {
            const m = await api(apiRepo(r.name, "/components/metadata?" + new URLSearchParams({ name, version })));
            meta = Object.assign({}, meta, Object.fromEntries(Object.entries(m).filter(([, value]) => value != null)));
          } catch (e) { if (e.status !== 400 && e.status !== 404) throw e; }
        }
        nodes = [card(name, version, [
          kv(t("col.version"), version), kv(t("meta.description"), meta.description), kv(t("helm.appVersion"), meta.appVersion),
          v ? null : h("p", { class: "hint" }, t("helm.unavailable"))])];
      } else {
        nodes = [card(t("helm.versions"), name, tbl([t("col.version"), t("meta.description"), t("helm.appVersion")],
          d.list.map((v) => h("tr", null,
            h("td", null, h("a", { href: link(name, v.version) }, v.version)),
            h("td", null, v.description || "—"), h("td", null, v.appVersion || "—"))), t("helm.noVersions"))),
          d.truncated ? truncNote(t("helm.truncated")) : null];
      }
    }
    if (isLive()) put(out, nodes, card(t("usage.title"), null, helmUsage(r, name, version)));
  } catch (e) {
    if (!isLive()) return;
    put(out, h("div", { class: "empty" }, e.status === 400 || e.status === 404 ? t("helm.unavailable") : t("detail.loadFailed")),
      card(t("usage.title"), null, helmUsage(r, name, version)));
    if (e.status !== 400 && e.status !== 404) handleError(e);
  }
}

// ---- tree browser ------------------------------------------------------------------

// viewTree: #browse/browse:<repo>[:<path>] — a lazy tree (left) and the
// detail of the selected node (right).
export async function viewTree(view, name, path) {
  const r = await api(apiRepo(name));
  let alive = true;
  state.leaving.push(() => { alive = false; });
  const fmt = r.format;
  const head = pageHead(r.name, h("p", { class: "badges" }, fmtBadge(fmt), typeBadge(r.type), repoFlags(r)),
    h("div", { class: "actions" },
      h("a", { class: "btn", href: browseLink() }, "← " + t("tree.back")),
      full(copyButton(r.url, null, t("repos.copyUrlFor", { name: r.name }), t("repos.copyUrl"))),
      h("a", { class: "btn", href: searchLink("generic", { repo: name }) }, icon("search"), t("tree.search")),
      state.me.admin || state.me.repositoryAdmin ? h("a", { class: "btn", href: adminRepoLink(r.name) }, t("tree.settings")) : null,
      canUpload(r) ? h("a", { class: "btn primary", href: uploadLink(r.name) }, icon("upload"), t("tree.upload")) : null),
    { eyebrow: t("tree.eyebrow") });
  if (fmt === "docker") {
    await viewDocker(view, r, path || "", head, () => alive);
    return;
  }
  if (r.type === "group") {
    const members = r.members || [];
    const cfg = MERGE_FORMATS.includes(fmt) && (state.me.admin || state.me.repositoryAdmin) ? await api(apiRepo(name, "/config")).catch(() => null) : null;
    put(view, head, h("div", { class: "two" },
      card(t("tree.members"), t("tree.groupNote"), members.length
        ? members.map((m) => h("div", { class: "listrow" }, h("a", { href: browseLink(m) }, h("strong", null, m)), h("a", { class: "btn small", href: browseLink(m) }, t("repos.browse"))))
        : h("div", { class: "empty" }, t("tree.noMembers"))),
      card(t("repo.info"), null, [kv(t("col.format"), fmtBadge(fmt)), kv(t("col.type"), typeBadge(r.type)), kv("URL", copyLine(r.url, t("repos.copyUrlFor", { name: r.name }))),
        cfg ? kv(t("rf.merge"), cfg.mergeMembers ? h("span", { class: "badge amber" }, t("rf.mergeOn")) : t("rf.mergeOff")) : null])),
    setupCard(r));
    return;
  }

  if (fmt === "helm") {
    await viewHelm(view, r, path || "", head, () => alive);
    return;
  }

  const treeEl = h("ul", { class: "tree", role: "tree", "aria-label": t("tree.aria", { name: r.name }) });
  const emptyEl = h("div", { class: "empty", hidden: true }, t("tree.empty"));
  const detail = h("div", { class: "detail-col" }, loading());
  const byLi = new WeakMap();
  const root = { kind: "dir", path: "", level: 0, children: null, expanded: true, group: treeEl, parent: null };
  let selected = null, focused = null, dseq = 0;
  let settled = false, restoring = false; // settled: initial selection done; restoring: handling Back/Forward

  const expandable = (n) => n.kind === "dir" || n.kind === "comp";

  function mk(kind, p, label, parent, extra) {
    const n = Object.assign({ kind, path: p, label, parent, level: parent.level + 1, children: null, expanded: false }, extra);
    const ico = kind === "dir" ? "folder" : kind === "comp" ? "box" : kind === "asset" ? "file" : "info";
    n.icoBox = h("span", { class: "tree-ico" }, icon(ico));
    n.row = h("div", { class: "tree-row" },
      h("span", { class: "twisty", "aria-hidden": "true" }, expandable(n) ? icon("chevron") : null),
      n.icoBox, h("span", { class: "tree-label" }, label));
    n.li = h("li", { role: "treeitem", "aria-level": String(n.level), "aria-selected": "false", "aria-label": label, tabindex: "-1", class: kind === "more" ? "tree-more" : null }, n.row);
    if (expandable(n)) {
      n.group = h("ul", { role: "group", hidden: true });
      n.li.setAttribute("aria-expanded", "false");
      n.li.appendChild(n.group);
    }
    byLi.set(n.li, n);
    return n;
  }

  function setKind(n, kind, c) {
    n.kind = kind;
    n.comp = c;
    put(n.icoBox, kind === "comp" ? icon("box") : icon("folder"));
  }

  // build turns a browse listing into child nodes: Maven version folders,
  // npm "-" folders and Go "@v" folders give component nodes (Decision 3).
  function build(node, entries, truncated) {
    const base = node.path ? node.path + "/" : "";
    const kids = [];
    const files = entries.filter((e) => !e.dir);
    const hasMeta = fmt === "maven" && files.some((e) => e.name === "maven-metadata.xml");
    for (const e of entries.filter((x) => x.dir)) {
      const p = base + e.name;
      const segs = p.split("/");
      if (hasMeta && segs.length >= 3) {
        kids.push(mk("comp", p, e.name, node, { comp: { group: segs.slice(0, -2).join("."), name: segs[segs.length - 2], version: e.name } }));
      } else {
        kids.push(mk("dir", p, e.name, node));
      }
    }
    // A Maven folder is a version folder when one of its files derives to a
    // component; the metadata guess above is corrected once it is listed.
    // A SNAPSHOT folder of timestamped builds holds one component per build.
    let builds = false;
    if (fmt === "maven" && node !== root && !node.synthetic) {
      const cs = files.map((e) => deriveComp(fmt, base + e.name)).filter(Boolean);
      builds = cs.some((c) => c.version !== node.label);
      if (cs.length && !builds) setKind(node, "comp", cs[0]);
      else if (node.kind === "comp") setKind(node, "dir", null);
    }
    const grouping = builds || (fmt === "npm" && base.endsWith("/-/")) || (fmt === "go" && base.endsWith("/@v/"));
    const comps = new Map();
    for (const e of files) {
      const p = base + e.name;
      const c = grouping ? deriveComp(fmt, p) : null;
      if (!c) {
        kids.push(mk("asset", p, e.name, node, { size: e.size, mod: e.lastModified, dl: e.downloads, ldl: e.lastDownloaded }));
        continue;
      }
      let cn = comps.get(c.version);
      if (!cn) {
        cn = mk("comp", base + c.version, c.version, node, { comp: c, synthetic: true });
        cn.children = [];
        comps.set(c.version, cn);
        kids.push(cn);
      }
      const an = mk("asset", p, e.name, cn, { size: e.size, mod: e.lastModified, dl: e.downloads, ldl: e.lastDownloaded });
      cn.children.push(an);
      cn.group.appendChild(an.li);
    }
    if (truncated) kids.push(mk("more", base + "\u0000more", t("tree.moreLabel"), node));
    node.children = kids;
    node.truncated = !!truncated;
    put(node.group, kids.map((k) => k.li));
    if (node === root) emptyEl.hidden = kids.length > 0;
  }

  async function load(node) {
    if (node.children) return;
    if (!node.pending) {
      node.pending = api(apiRepo(name, "/browse?path=" + enc(node.path ? node.path + "/" : "")))
        .then((d) => { if (alive) build(node, d.entries || [], d.truncated); })
        .finally(() => { node.pending = null; });
    }
    await node.pending;
  }

  async function expand(node) {
    if (node === root || !expandable(node)) return;
    await load(node);
    node.expanded = true;
    node.li.setAttribute("aria-expanded", "true");
    node.group.hidden = false;
  }

  function collapse(node) {
    if (!expandable(node) || node === root) return;
    node.expanded = false;
    node.li.setAttribute("aria-expanded", "false");
    node.group.hidden = true;
  }

  function focusItem(node, move) {
    if (!node || node === root) return;
    if (focused && focused !== node && focused.li) focused.li.setAttribute("tabindex", "-1");
    focused = node;
    node.li.setAttribute("tabindex", "0");
    if (move) node.li.focus();
  }

  function select(node, o) {
    if (!alive) return;
    o = o || {};
    if (selected && selected.li) selected.li.setAttribute("aria-selected", "false");
    selected = node;
    rootBtn.classList.toggle("active", node === root);
    if (node !== root) {
      node.li.setAttribute("aria-selected", "true");
      focusItem(node, o.focus);
    }
    if (!o.keepHash && !restoring && node.kind !== "more") {
      // Each user selection is a history entry, so Back returns to the previous node;
      // the initial (deep-link) selection only rewrites the current one.
      const to = browseLink(name, node === root ? "" : node.path);
      if (to !== location.hash) history[settled ? "pushState" : "replaceState"](null, "", to);
    }
    if (!o.noDetail) renderDetail(node);
  }

  const run = (fn) => Promise.resolve().then(fn).catch((e) => { if (alive) handleError(e); });

  // afterDelete reloads the nearest ancestor that still has content and
  // selects it.
  async function afterDelete(start) {
    let p = start || root;
    for (;;) {
      p.children = null;
      await load(p);
      if (!alive) return;
      if (p === root || (p.children && p.children.length)) break;
      p = p.parent || root;
    }
    Object.assign(r, await api(apiRepo(name))); // file counts changed
    if (!alive) return;
    if (p !== root) await expand(p);
    if (!alive) return;
    select(p, { focus: p !== root });
    if (p === root && root.children.length) focusItem(root.children[0], true);
  }

  const optsFor = (node) => ({
    assetHref: (p) => browseLink(name, p),
    onAsset: (p) => run(() => reveal(p, true)),
    onPath: (p) => run(() => reveal(p, true)),
    onDeleted: () => afterDelete(node.parent),
    // A truncated listing may hide some of the component's files.
    incomplete: node.truncated || (node.synthetic && node.parent.truncated) ? t("del.truncated") : null,
  });

  function folderFiles(node) {
    const panel = card(t("col.files"), node.path || r.name, null);
    panel.appendChild(tbl([t("col.name"), { t: t("col.size"), cls: "num" }, t("col.updated"), t("asset.download")],
      (node.children || []).filter((k) => k.kind !== "more").map((k) => h("tr", null,
        h("td", null, h("a", { href: browseLink(name, k.path), onclick: (ev) => { ev.preventDefault(); run(() => reveal(k.path, true)); } },
          icon(k.kind === "asset" ? "file" : "folder"), " ", k.label)),
        h("td", { class: "num" }, k.kind === "asset" ? fmtBytes(k.size) : "—"),
        h("td", { class: "nowrap" }, k.mod ? fmtDate(k.mod) : "—"),
        h("td", null, k.kind === "asset" ? h("a", { class: "btn small", href: sameOrigin(r, k.path), download: "" }, t("asset.download")) : "—"))), t("tree.empty")));
    return panel;
  }

  function rootDetail() {
    const n = root.children ? root.children.filter((k) => k.kind !== "more").length : 0;
    return h("div", { class: "stack" },
      card(t("repo.info"), r.name, [
        kv(t("col.format"), fmtBadge(fmt)), kv(t("col.type"), typeBadge(r.type)), kv(t("col.status"), onlineBadge(r.online)),
        kv("URL", copyLine(r.url, t("repos.copyUrlFor", { name: r.name }))),
        r.remote ? kv(t("repo.remote"), h("code", null, r.remote)) : null,
        kv(t("col.files"), fmtNum(r.assets)), kv(t("col.size"), fmtBytes(r.bytes)),
        kv(t("tree.children"), root.truncated ? n + "+" : String(n))]),
      folderFiles(root), setupCard(r));
  }

  // folderDelete (raw hosted, delete privilege) deletes every file under a folder
  // stored before the request; files the user may not delete stay.
  const folderDelete = (node) => deleteButton(t("del.folder"), async () => ({
    text: t("del.folderText", { path: node.path + "/" }),
    del: async () => {
      const d = await api(apiRepo(name, "/folder?path=" + enc(node.path + "/")), { method: "DELETE" });
      const close = h("button", { type: "button", class: "btn primary" }, t("common.close"));
      const m = modal(t("del.folderDone"), [kv(t("del.fAssets"), fmtNum(d.assets)), kv(t("del.fBytes"), fmtBytes(d.bytes)),
        kv(t("del.fDenied"), fmtNum(d.denied)), kv(t("del.fChanged"), fmtNum(d.changed)),
        d.denied || d.changed ? h("div", { class: "notice amber" }, t("del.fKept")) : null], [close], { cls: "modal-small" });
      close.addEventListener("click", m.close);
    },
  }), () => afterDelete(node.parent));

  function folderDetail(node) {
    const n = node.children.filter((k) => k.kind !== "more").length;
    return h("div", { class: "stack" },
      card(node.label, t("tree.folder"), [
        kv(t("col.repo"), repoLink(r.name)), kv(t("asset.path"), copyLine(node.path + "/", t("asset.copyPath"))),
        kv(t("tree.children"), node.truncated ? n + "+" : String(n)),
        fmt === "raw" && canDelete(r) ? h("div", { class: "actions" }, folderDelete(node)) : null]),
      folderFiles(node), node.truncated ? truncNote(t("tree.moreText")) : null);
  }

  async function renderDetail(node) {
    const n = ++dseq;
    put(detail, loading());
    try {
      let out;
      if (node === root) {
        await load(root);
        out = rootDetail();
      } else if (node.kind === "dir" || node.kind === "comp") {
        await load(node);
        // Listing may turn a guessed Maven version folder back into a folder.
        if (node.kind === "comp" && node.comp) {
          const assets = node.children.filter((k) => k.kind === "asset" && (node.synthetic || deriveComp(fmt, k.path)))
            .map((k) => ({ path: k.path, size: k.size, lastModified: k.mod, downloads: k.dl, lastDownloaded: k.ldl }));
          out = componentView(r, node.comp, assets, optsFor(node));
        } else {
          out = folderDetail(node);
        }
      } else if (node.kind === "asset") {
        out = await assetView(r, node.path, optsFor(node));
      } else {
        out = card(t("tree.moreLabel"), null, [truncNote(t("tree.moreText")),
          h("a", { href: searchLink("generic", { repo: name }) }, t("tree.search"))]);
      }
      if (alive && n === dseq) put(detail, out);
    } catch (e) {
      if (alive && n === dseq) {
        put(detail, h("div", { class: "empty" }, t("detail.loadFailed")));
        handleError(e);
      }
    }
  }

  // reveal expands the ancestors of target one level at a time and selects
  // it. A path outside the listed entries still shows its asset details.
  async function reveal(target, focus) {
    target = target.replace(/\/+$/, "");
    let node = root;
    for (;;) {
      await load(node);
      if (!alive) return;
      await expand(node);
      if (!alive) return;
      const kids = node.children;
      let next = kids.find((k) => k.path === target && k.kind !== "more");
      if (next) {
        await expand(next);
        if (!alive) return;
        select(next, { focus });
        if (focus === undefined) next.li.scrollIntoView({ block: "nearest" });
        return;
      }
      next = kids.find((k) => expandable(k) && !k.synthetic && target.startsWith(k.path + "/")) ||
        kids.find((k) => k.synthetic && k.children.some((a) => a.path === target));
      if (!next) break;
      node = next;
    }
    select(node, { noDetail: true, keepHash: true });
    const n = ++dseq;
    let out;
    try {
      out = [truncNote(t("tree.outside")), await assetView(r, target, { assetHref: optsFor(node).assetHref, onAsset: optsFor(node).onAsset })];
    } catch (e) {
      if (!alive) return;
      if (e.status !== 404) throw e;
      out = h("div", { class: "empty" }, t("tree.notFound", { path: target }));
    }
    if (alive && n === dseq) put(detail, out);
  }

  // Mouse: a click selects (and opens) a node; the twisty only toggles.
  treeEl.addEventListener("click", (ev) => {
    const li = ev.target.closest("[role=treeitem]");
    const node = li && byLi.get(li);
    if (!node || !node.row.contains(ev.target)) return;
    if (ev.target.closest(".twisty")) {
      focusItem(node, true);
      run(() => (node.expanded ? collapse(node) : expand(node)));
      return;
    }
    select(node, { focus: true });
    if (expandable(node) && !node.expanded) run(() => expand(node));
  });

  // Keyboard (WAI-ARIA tree): arrows move, Right opens, Left closes or goes
  // to the parent, Enter selects.
  const visible = () => [...treeEl.querySelectorAll("[role=treeitem]")].filter((li) => !li.parentElement.closest("[role=group][hidden]"));
  treeEl.addEventListener("keydown", (ev) => {
    const li = ev.target.closest("[role=treeitem]");
    const node = li && byLi.get(li);
    if (!node) return;
    const vis = visible();
    const i = vis.indexOf(li);
    const go = (el) => { if (el) focusItem(byLi.get(el), true); };
    switch (ev.key) {
      case "ArrowDown": go(vis[i + 1]); break;
      case "ArrowUp": go(vis[i - 1]); break;
      case "Home": go(vis[0]); break;
      case "End": go(vis[vis.length - 1]); break;
      case "ArrowRight":
        if (expandable(node)) {
          if (!node.expanded) run(() => expand(node));
          else if (node.children && node.children.length) focusItem(node.children[0], true);
        }
        break;
      case "ArrowLeft":
        if (expandable(node) && node.expanded) collapse(node);
        else if (node.parent !== root) focusItem(node.parent, true);
        break;
      case "Enter":
      case " ":
        select(node, { focus: true });
        break;
      default:
        return;
    }
    ev.preventDefault();
  });

  // The repository line above the tree selects the root (repository details).
  const rootBtn = h("button", { type: "button", class: "tree-root" }, icon("repository"), h("span", null, r.name));
  rootBtn.addEventListener("click", () => select(root));
  put(view, head,
    h("div", { class: "browser" },
      h("section", { class: "card tree-card" }, rootBtn, treeEl, emptyEl, h("p", { class: "notice" }, t("tree.hint"))),
      detail));

  if (path) await reveal(path);
  else {
    await load(root);
    select(root, { keepHash: true });
  }
  if (!focused && root.children && root.children.length) focusItem(root.children[0]);
  settled = true;

  // Back/Forward between selections: restore the node in place instead of
  // re-rendering the whole tree (app.js skips its hashchange handler then).
  if (alive) {
    state.onPop = (rt) => {
      if (!alive || rt.key !== "browse/browse" || rt.params[0] !== name) return false;
      run(async () => {
        restoring = true;
        try {
          if (rt.params[1]) await reveal(rt.params[1]);
          else select(root, { keepHash: true });
        } finally {
          restoring = false;
        }
      });
      return true;
    };
    state.leaving.push(() => { state.onPop = null; });
  }
}
