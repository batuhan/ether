import {
  plugin,
  PluginHttpError,
  type CatalogTitleSummary,
  type EtherHost,
  type Manifest,
  type PluginContext,
} from "../../typescript/src/index.ts";
import manifest from "./manifest.json" with { type: "json" };
import en from "./i18n/en.json" with { type: "json" };

// put.io API v2 (https://api.put.io/v2/docs). The OAuth token reads the file
// list; media URLs take the narrower account download token
// (GET /account/info?download_token=1), which put.io accepts only on media
// endpoints. Its own Roku and Kodi apps send it as ?oauth_token= too, which
// survives the 302 to the storage host where an Authorization header would
// be dropped across origins.
const API = "https://api.put.io/v2";
const PAGE = 1000;
// One sync step reads at most this many pages before handing the cursor to
// the next job call, so a large account never runs into one call's budget.
const PAGES_PER_STEP = 20;
const VIDEO = /\.(mkv|mp4|m4v|avi|mov|ts|m2ts|webm|wmv|mpg|mpeg)$/i;
const EPISODE = /(?:^|[^a-z0-9])s(\d{1,2})[ ._-]?e(\d{1,3})(?:[ ._-]?e(\d{1,3}))?/i;
const ALT_EPISODE = /(?:^|[^a-z0-9])(\d{1,2})x(\d{2,3})(?:[^a-z0-9]|$)/i;
const SAMPLE = /(^|[^a-z])(sample|trailer|featurette)([^a-z]|$)/i;
// Bonus material folders, as Plex and Jellyfin name them: their videos are
// not the title itself.
const EXTRAS = /^(featurettes?|extras?|deleted scenes|behind the scenes|interviews?|shorts|bonus|trailers?|other)$/i;
// Release tags that end the title part of a file or folder name.
const TAGS =
  /\b(2160p|1080p|1080i|720p|576p|480p|4k|uhd|hdr|hdr10|dv|dovi|web[ .-]?dl|webrip|web|bluray|blu[ .-]?ray|bdrip|brrip|remux|hdtv|dvdrip|x264|x265|h ?264|h ?265|hevc|avc|aac|ac3|eac3|ddp?5|dts|truehd|atmos|proper|repack|extended|unrated|imax|complete|season|multi|dual)\b/i;

type PutioFile = {
  id: number;
  parent_id: number | null;
  name: string;
  size: number;
  file_type: string;
  extension?: string;
};
type Entry = { id: number; name: string; size: number; season?: number; episode?: number; path: string };
type Guess = { title: string; year?: number; season?: number; episode?: number; series: boolean };
type Match = { tmdbId: number; type: "movie" | "series"; title: string; year?: number };
type SyncState = { cursor?: string; folders: Record<string, { n: string; p: number | null }>; videos: PutioFile[] };

const read = <T>(v: unknown): T => v as T;
const parse = <T>(value: string | null, fallback: T): T => {
  try {
    return value ? (JSON.parse(value) as T) : fallback;
  } catch {
    return fallback;
  }
};

function token(ctx: PluginContext): string {
  try {
    return String(ctx.ether.secret.get("token") || "").trim();
  } catch {
    return "";
  }
}

// fail reports a route failure the way Ether shows it in plugin health:
// auth for a rejected token, rate_limited and upstream_unavailable back off.
function fail(status: number, code: string, message: string, retryAfterSeconds?: number): never {
  throw new PluginHttpError(status, code, message, retryAfterSeconds);
}

function api(ctx: PluginContext, method: string, path: string, form?: Record<string, string>) {
  const key = token(ctx);
  if (!key) fail(401, "invalid_settings", ctx.t("noToken"));
  const res = ctx.ether.http.fetch({
    url: API + path,
    method,
    headers: {
      Authorization: "Bearer " + key,
      Accept: "application/json",
      ...(form ? { "Content-Type": "application/x-www-form-urlencoded" } : {}),
    },
    // QuickJS has no URLSearchParams.
    ...(form
      ? {
          body: Object.entries(form)
            .map(([k, v]) => `${encodeURIComponent(k)}=${encodeURIComponent(v)}`)
            .join("&"),
        }
      : {}),
  });
  if (res.status === 401 || res.status === 403) fail(401, "auth", ctx.t("badToken"));
  if (res.status === 429) {
    const reset = Number(res.headers?.["X-Ratelimit-Reset"] ?? res.headers?.["x-ratelimit-reset"]);
    const wait = Number.isFinite(reset) && reset > 0 ? Math.max(1, Math.ceil(reset - Date.now() / 1000)) : 60;
    fail(429, "rate_limited", "put.io is rate limiting requests.", Math.min(wait, 300));
  }
  if (res.status < 200 || res.status >= 300)
    fail(502, "upstream_unavailable", "put.io answered HTTP " + res.status + ".");
  try {
    return typeof res.body === "string" ? JSON.parse(res.body) : res.body;
  } catch {
    fail(502, "upstream_unavailable", "put.io answered with invalid JSON.");
  }
}

// downloadToken returns the media-only download token, kept sealed in a
// derived secret so it never lands in KV, logs or stream answers.
function downloadToken(ctx: PluginContext): string {
  let saved = "";
  try {
    saved = String(ctx.ether.secret.get("downloadToken") || "");
  } catch {
    saved = "";
  }
  if (saved) return saved;
  const info = api(ctx, "GET", "/account/info?download_token=1")?.info;
  const value = String(info?.download_token || "");
  if (!value) fail(502, "upstream_unavailable", "put.io returned no download token.");
  ctx.ether.secret.set("downloadToken", value);
  return value;
}

// guess turns a release or folder name into a catalogue query: the words
// before the year or the first release tag, with dots and underscores as spaces.
export function guess(name: string): Guess {
  const base = name.replace(VIDEO, "").replace(/[._]+/g, " ").replace(/\s+/g, " ").trim();
  const ep = base.match(EPISODE) ?? base.match(ALT_EPISODE);
  let cut = base.length;
  if (ep && ep.index !== undefined) cut = Math.min(cut, ep.index);
  const tag = base.match(TAGS);
  if (tag && tag.index !== undefined && tag.index > 0) cut = Math.min(cut, tag.index);
  // The release year is the last one before the tags, so a year inside the
  // title ("Blade Runner 2049 (2017)") stays part of it.
  const years = [...base.slice(0, cut).matchAll(/(?<=^|[\s([])((?:19|20)\d{2})(?=[\s)\]]|$)/g)].filter(
    (m) => m.index! > 0,
  );
  const year = years.at(-1);
  if (year) cut = Math.min(cut, year.index!);
  const title = base
    .slice(0, cut)
    .replace(/[[(][^\])]*[\])]?/g, " ")
    .replace(/[-\s]+$/g, "")
    .replace(/\s+/g, " ")
    .trim();
  const out: Guess = { title, series: !!ep };
  if (year) out.year = Number(year[1]);
  if (ep) {
    out.season = Number(ep[1]);
    out.episode = Number(ep[2]);
  }
  return out;
}

const norm = (s: string) =>
  s
    .normalize("NFKD")
    .replace(/\p{M}/gu, "")
    .toLocaleLowerCase()
    .replace(/&/g, " and ")
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .replace(/^the /, "")
    .trim();

const kindMatches = (type: string, series: boolean) =>
  series ? type === "show" || type === "series" : type === "movie";

// Titles in Ether's long-tail search index carry no year until their details
// are read; a sync reads at most this many details to tell same-named
// titles apart by year.
const MAX_DETAIL_READS = 5;

// match finds the one catalogue title a guess names: same normalized title,
// same kind, and the same year when the name carries one (a show's year may
// differ by one, as release names often carry the season's year). A show
// named without a year takes the catalogue's first same-named show, which
// is its most popular. A sync asks the catalogue once per distinct guess;
// nothing is remembered across syncs, so a title the catalogue learns later
// matches on the next one.
export function match(ctx: PluginContext, g: Guess, seen: Map<string, Match | null>): Match | undefined {
  if (!g.title) return undefined;
  const memo = (g.series ? "s:" : "m:") + norm(g.title) + ":" + (g.year ?? "");
  if (seen.has(memo)) return seen.get(memo) ?? undefined;
  const found = read<{ titles: CatalogTitleSummary[] }>(ctx.ether.catalog.search(g.title, 20, 0)).titles || [];
  const wanted = norm(g.title);
  const kind = found.filter((t) => t.tmdbId && kindMatches(t.type, g.series));
  let same = kind.filter((t) => norm(t.title) === wanted);
  // A show renamed after its first seasons ("Mythic Quest: Raven's Banquet"
  // is now "Mythic Quest") keeps its old name in release names: take the one
  // show whose name starts the guess.
  if (!same.length && g.series) {
    const prefixed = kind.filter((t) => wanted.startsWith(norm(t.title) + " "));
    if (prefixed.length === 1) same = prefixed;
  }
  if (g.year) {
    for (const t of same.filter((t) => !t.year).slice(0, MAX_DETAIL_READS)) {
      try {
        // The search answer's id is the catalogue key, for movies and shows.
        const full = read<CatalogTitleSummary | null>(ctx.ether.catalog.get(String(t.id)));
        if (full?.year) t.year = full.year;
      } catch {
        // An unreadable title stays undated and cannot match by year.
      }
    }
  }
  // Search answers best first, so among several titles of that name and
  // year the first is the one meant.
  const dated = g.year
    ? same.filter((t) => t.year === g.year || (g.series && t.year !== undefined && Math.abs(t.year - g.year) <= 1))
    : same;
  const pick = dated.length ? dated[0] : !g.year && (same.length === 1 || g.series) ? same[0] : undefined;
  const out: Match | null = pick
    ? {
        tmdbId: pick.tmdbId!,
        type: g.series ? "series" : "movie",
        title: pick.title,
        ...(pick.year ? { year: pick.year } : {}),
      }
    : null;
  seen.set(memo, out);
  return out ?? undefined;
}

// pathOf is a file's folder chain below the put.io root, outermost first.
function pathOf(state: SyncState, f: PutioFile): string[] {
  const out: string[] = [];
  let p = f.parent_id;
  for (let depth = 0; p && depth < 16; depth++) {
    const folder = state.folders[String(p)];
    if (!folder) break;
    out.unshift(folder.n);
    p = folder.p;
  }
  return out;
}

// identify guesses a video from its own name and, when that names no title
// (as in "S01E02.mkv" or "01.mkv"), from its folders, innermost first.
export function identify(name: string, folders: string[]): Guess {
  const own = guess(name);
  if (own.title && (own.series || own.year)) return own;
  for (let i = folders.length - 1; i >= 0; i--) {
    const up = guess(folders[i]);
    if (!up.title || /^(season|series|s)\s*\d+$/i.test(up.title)) continue;
    if (own.series) return { ...up, series: true, season: own.season, episode: own.episode };
    const season = folders[i + 1]?.match(/season\s*(\d{1,2})|^s(\d{1,2})$/i);
    const ep = name.match(/(?:^|[^0-9])(?:e|ep|episode\s*)?(\d{1,3})(?:[^0-9]|$)/i);
    if (season && ep) return { ...up, series: true, season: Number(season[1] ?? season[2]), episode: Number(ep[1]) };
    return up.year || !own.title ? up : own;
  }
  return own;
}

// releaseName is what Ether ranks and checks the title of. A file whose own
// name does not carry the title (matched from its folder, as in
// "Severance/Season 1/S01E03.mkv") is named after the title it matched.
export function releaseName(file: string, m: Match, g: Guess): string {
  const base = file.replace(VIDEO, "");
  if (norm(guess(file).title) === norm(m.title)) return base;
  const pad = (n?: number) => String(n ?? 0).padStart(2, "0");
  const id = m.type === "series" ? `S${pad(g.season)}E${pad(g.episode)}` : String(m.year ?? g.year ?? "");
  const rest = base.replace(EPISODE, " ").replace(ALT_EPISODE, " ").trim();
  return [m.title, id, rest].filter(Boolean).join(" ");
}

function listStep(ctx: PluginContext, state: SyncState) {
  for (let pages = 0; pages < PAGES_PER_STEP; pages++) {
    const page = state.cursor
      ? api(ctx, "POST", "/files/list/continue", { cursor: state.cursor, per_page: String(PAGE) })
      : api(ctx, "GET", `/files/list?parent_id=-1&per_page=${PAGE}&file_type=FOLDER,VIDEO`);
    for (const f of (page?.files ?? []) as PutioFile[]) {
      if (f.file_type === "FOLDER") state.folders[String(f.id)] = { n: f.name, p: f.parent_id };
      else if (f.file_type === "VIDEO" && VIDEO.test(f.name) && !SAMPLE.test(f.name)) {
        state.videos.push({ id: f.id, parent_id: f.parent_id, name: f.name, size: f.size, file_type: "VIDEO" });
      }
    }
    state.cursor = page?.cursor || undefined;
    if (!state.cursor) return true;
  }
  return false;
}

// index groups the listed videos by catalogue title and writes one KV entry
// per title, replacing the previous sync's.
function index(ctx: PluginContext, state: SyncState) {
  const byTitle: Record<string, { match: Match; files: Entry[] }> = {};
  const unmatched: string[] = [];
  const seen = new Map<string, Match | null>();
  for (const f of state.videos) {
    const folders = pathOf(state, f);
    if (folders.some((name) => EXTRAS.test(name.trim()))) continue;
    const g = identify(f.name, folders);
    const m = match(ctx, g, seen);
    const path = [...folders, f.name].join("/");
    if (!m) {
      unmatched.push(path);
      continue;
    }
    const key = `index:${m.type}:${m.tmdbId}`;
    const slot = (byTitle[key] ||= { match: m, files: [] });
    slot.files.push({
      id: f.id,
      name: releaseName(f.name, m, g),
      size: f.size,
      path,
      ...(m.type === "series" && g.season !== undefined ? { season: g.season, episode: g.episode } : {}),
    });
  }
  const previous = new Set(read<string[]>(ctx.ether.kv.list("index:")));
  for (const [key, value] of Object.entries(byTitle)) {
    ctx.ether.kv.put(key, JSON.stringify(value));
    previous.delete(key);
  }
  for (const key of previous) ctx.ether.kv.delete(key);
  const titles = Object.values(byTitle).map((v) => v.match);
  ctx.ether.kv.put("titles", JSON.stringify(titles));
  ctx.ether.kv.put("unmatched", JSON.stringify(unmatched.sort()));
  ctx.ether.kv.put(
    "synced",
    JSON.stringify({
      at: new Date().toISOString(),
      videos: state.videos.length,
      movies: titles.filter((t) => t.type === "movie").length,
      shows: titles.filter((t) => t.type === "series").length,
    }),
  );
}

function sync(ctx: PluginContext, continuation: unknown) {
  const state: SyncState =
    continuation && typeof continuation === "object" && "cursor" in (continuation as object)
      ? parse<SyncState>(ctx.ether.kv.get("sync:state"), { folders: {}, videos: [] })
      : { folders: {}, videos: [] };
  const done = listStep(ctx, state);
  if (!done) {
    ctx.ether.kv.put("sync:state", JSON.stringify(state));
    return { continueInMs: 0, continuation: { cursor: true }, progress: `${state.videos.length} videos read` };
  }
  ctx.ether.kv.delete("sync:state");
  // A changed download token (put.io rotates it when the password changes)
  // is fetched again on the next play.
  ctx.ether.secret.delete("downloadToken");
  index(ctx, state);
  return { done: true, progress: `${state.videos.length} videos read` };
}

function titles(ctx: PluginContext): Match[] {
  return parse<Match[]>(ctx.ether.kv.get("titles"), []);
}

export function createPlugin(host?: EtherHost) {
  return plugin({
    manifest: manifest as Manifest,
    host,
    strings: { en },
    routes: {
      health(ctx) {
        return token(ctx) ? { status: "ok" } : { status: "attention", reason: ctx.t("noToken") };
      },
      test(ctx) {
        try {
          const info = api(ctx, "GET", "/account/info")?.info;
          return { ok: true, message: ctx.t("connected", { user: String(info?.username || "") }) };
        } catch (e) {
          return { ok: false, message: (e as Error).message };
        }
      },
      job(req, ctx) {
        if (!token(ctx)) return { done: true, progress: ctx.t("noToken") };
        // The hourly schedule makes one call; it hands the paged listing
        // to a continuation job, as the owner's Sync button does.
        if (req.name === "refresh") return { job: "/ether/job/sync", label: "$t:syncing" };
        if (req.name !== "sync") return { failed: "Unknown job." };
        return sync(ctx, req.continuation);
      },
      catalog(req, ctx) {
        const type = req.id === "putio-shows" ? "series" : "movie";
        const list = titles(ctx)
          .filter((t) => t.type === type)
          .sort((a, b) => a.title.localeCompare(b.title));
        // Ether reads at most 40 pages per sync (stremio.MaxCatalogPages);
        // 500 a page covers a list's 2,000-title ceiling in four.
        const page = list.slice(req.skip, req.skip + 500);
        return {
          metas: page.map((t) => ({
            id: `tmdb:${t.tmdbId}`,
            type,
            name: t.title,
            ...(t.year ? { releaseInfo: String(t.year) } : {}),
          })),
          hasMore: req.skip + page.length < list.length,
        } as never;
      },
      stream(req, ctx) {
        const parts = req.id.match(/^tmdb:(\d+)(?::(\d+):(\d+))?$/);
        if (!parts) return { streams: [] };
        const type = req.type === "series" ? "series" : "movie";
        const entry = parse<{ files: Entry[] } | null>(ctx.ether.kv.get(`index:${type}:${parts[1]}`), null);
        const files = (entry?.files ?? []).filter(
          (f) => type === "movie" || (f.season === Number(parts[2]) && f.episode === Number(parts[3])),
        );
        return {
          streams: files.map((f) => ({
            name: ctx.t("release"),
            title: f.path,
            ether: { lazy: true, id: String(f.id), releaseName: f.name, size: f.size },
          })),
        };
      },
      openStream(req, ctx) {
        if (!/^\d+$/.test(req.streamId)) fail(404, "not_found", "Unknown put.io file.");
        return {
          url: `${API}/files/${req.streamId}/stream?oauth_token=${encodeURIComponent(downloadToken(ctx))}`,
        };
      },
      view(req, ctx) {
        const synced = parse<{ at: string; videos: number; movies: number; shows: number } | null>(
          ctx.ether.kv.get("synced"),
          null,
        );
        const unmatched = parse<string[]>(ctx.ether.kv.get("unmatched"), []);
        const size = 25;
        const last = Math.max(1, Math.ceil(unmatched.length / size));
        const asked = Number(req.query.page);
        const page = Number.isSafeInteger(asked) ? Math.min(last, Math.max(1, asked)) : 1;
        const start = (page - 1) * size;
        const shown = unmatched.slice(start, start + size);
        const pageButton = (to: number, label: string) => ({
          kind: "widget",
          widget: "ether.actionButton",
          props: { action: "page", label, params: { page: to }, variant: "outline" },
        });
        const body: any[] = [
          { kind: "widget", widget: "ether.actionButton", props: { action: "sync", label: "$t:sync" } },
        ];
        if (synced) {
          body.push(
            {
              kind: "stat-tile",
              iconKey: "film",
              accent: "primary",
              label: "$t:matchedMovies",
              value: { $: "movies" },
            },
            { kind: "stat-tile", iconKey: "tv", accent: "primary", label: "$t:matchedShows", value: { $: "shows" } },
            {
              kind: "stat-tile",
              iconKey: "alert",
              accent: "muted",
              label: "$t:unmatchedCount",
              value: { $: "unmatched" },
            },
          );
          const blocks: any[] = shown.length
            ? [
                {
                  kind: "text",
                  content: ctx.t("showing", { first: start + 1, last: start + shown.length, total: unmatched.length }),
                },
                ...shown.map((_, i) => ({ kind: "text", content: { $: `u${i}` } })),
              ]
            : [{ kind: "text", content: "$t:allMatched" }];
          if (page > 1) blocks.push(pageButton(page - 1, "$t:previousPage"));
          if (page < last) blocks.push(pageButton(page + 1, "$t:nextPage"));
          body.push({ kind: "panel", title: "$t:unmatched", blocks });
        } else {
          body.push({ kind: "text", content: token(ctx) ? "$t:notSynced" : "$t:noToken" });
        }
        return {
          spec: {
            specVersion: 1,
            layout: "list",
            header: [{ kind: "page-header", title: "$t:page", description: "$t:description" }],
            body,
          },
          data: {
            movies: String(synced?.movies ?? 0),
            shows: String(synced?.shows ?? 0),
            unmatched: String(unmatched.length),
            ...Object.fromEntries(shown.map((p, i) => [`u${i}`, p])),
          },
        } as never;
      },
      action(req, ctx) {
        if (req.action === "page") {
          const input = (req.input as { params?: { page?: number }; page?: number }) ?? {};
          return { open: { page: "library", params: { page: String(input.params?.page ?? input.page ?? 1) } } };
        }
        if (req.action === "sync") {
          if (!token(ctx)) throw new Error(ctx.t("noToken"));
          return { job: "/ether/job/sync", label: "$t:syncing", toast: ctx.t("syncing") };
        }
        throw new Error("Unknown action.");
      },
    },
  });
}

export const handle = createPlugin().handle;
