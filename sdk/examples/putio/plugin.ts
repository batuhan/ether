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
// One listing step reads at most this many pages and stores them as one
// chunk, so no stored value grows with the size of the account.
const PAGES_PER_STEP = 20;
// The index lives in a fixed number of buckets per generation, so the key
// count never depends on how many titles the account holds.
const BUCKETS = 64;
// A sync whose listing is unchanged skips matching, but matches again at
// least this often so titles the catalogue learns later are picked up.
const REMATCH_MS = 24 * 3600 * 1000;
// The plugin page lists at most this many unmatched videos.
const MAX_UNMATCHED = 2000;
const VIDEO = /\.(mkv|mp4|m4v|avi|mov|ts|m2ts|webm|wmv|mpg|mpeg)$/i;
const EPISODE = /(?:^|[^a-z0-9])s(\d{1,2})[ ._-]?e(\d{1,3})(?:[ ._-]?e(\d{1,3}))?/i;
const ALT_EPISODE = /(?:^|[^a-z0-9])(\d{1,2})x(\d{2,3})(?:[^a-z0-9]|$)/i;
const SAMPLE = /(^|[^a-z])(sample|trailer|featurette)([^a-z]|$)/i;
// Bonus material folders, as Plex and Jellyfin name them: their videos are
// not the title itself.
const EXTRAS = /^(featurettes?|extras?|deleted scenes|behind the scenes|interviews?|shorts|bonus|trailers?|other)$/i;
// Release tags that end the title part of a name. Only tags no title uses
// as a word are listed: "web", "complete" or "extended" can be part of a
// title ("Charlotte's Web"), and the year ends the title before them anyway.
const TAGS =
  /\b(2160p|1080p|1080i|720p|576p|480p|uhd|hdr10\+?|dovi|web[ .-]?dl|webrip|bluray|blu[ .-]?ray|bdrip|brrip|remux|hdtv|dvdrip|x264|x265|h ?264|h ?265|hevc|aac|ac3|eac3|ddp?5|dts|truehd)\b/i;

type PutioFile = { id: number; parent_id: number | null; name: string; size: number; file_type: string };
// A listed video, stored compactly: id, parent folder id, name, size.
type Video = [number, number | null, string, number];
type Entry = { id: number; name: string; size: number; season?: number; episode?: number; path: string };
type Guess = { title: string; year?: number; season?: number; episode?: number; series: boolean };
type Match = { tmdbId: number; type: "movie" | "series"; title: string; year?: number };
type Bucket = Record<string, { match: Match; files: Entry[] }>;
// The sync job's continuation: which phase it is in and where it stopped.
type Step = {
  phase: "list" | "index";
  gen: number;
  chunk: number;
  chunks?: number;
  cursor?: string;
  hash?: number;
  videos?: number;
};
type Current = { gen: number; hash: number; matchedAt: number; version?: string };
type Synced = { at: string; videos: number; movies: number; shows: number; unmatched: number };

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
// before the episode marker, the release year or the first release tag, with
// dots and underscores as spaces. The year is found before tags, so a title
// word that is also a tag ("Charlottes.Web.2006") stays in the title.
export function guess(name: string): Guess {
  const base = name.replace(VIDEO, "").replace(/[._]+/g, " ").replace(/\s+/g, " ").trim();
  const ep = base.match(EPISODE) ?? base.match(ALT_EPISODE);
  let cut = ep?.index ?? base.length;
  // "Season 1" and "S01" (a season pack's folder) end the title too.
  const tag = base.match(TAGS) ?? base.match(/\b(?:season\s*\d{1,2}|s\d{1,2})\b/i);
  const tagAt = tag?.index !== undefined && tag.index > 0 ? tag.index : base.length;
  // The release year is the last one before the episode marker and the
  // first tag, so a year inside the title ("Blade Runner 2049 (2017)")
  // stays part of it.
  const years = [...base.slice(0, Math.min(cut, tagAt)).matchAll(/(?<=^|[\s([])((?:19|20)\d{2})(?=[\s)\]]|$)/g)].filter(
    (m) => m.index! > 0,
  );
  const year = years.at(-1);
  cut = Math.min(cut, year ? year.index! : tagAt);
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
  // Copies: years read below are filled in on these, not on the host's answer.
  const kind = found.filter((t) => t.tmdbId && kindMatches(t.type, g.series)).map((t) => ({ ...t }));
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

type Folders = Record<string, { n: string; p: number | null }>;

// pathOf is a file's folder chain below the put.io root, outermost first.
function pathOf(folders: Folders, parent: number | null): string[] {
  const out: string[] = [];
  let p = parent;
  for (let depth = 0; p && depth < 16; depth++) {
    const folder = folders[String(p)];
    if (!folder) break;
    out.unshift(folder.n);
    p = folder.p;
  }
  return out;
}

// An episode number in a file named inside a "Season N" folder: a leading
// number ("03 - Who Is Alive.mkv") or one after e, ep or episode. Codec and
// audio tags are not read as numbers ("H.264", "DDP5.1").
const FOLDER_EPISODE = /^(?:e|ep|episode)?\s*(\d{1,3})(?![\d.])|(?:^|[^a-z])(?:e|ep|episode)\s*(\d{1,3})(?!\d)/i;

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
    const ep = name.replace(VIDEO, "").replace(/[._]+/g, " ").trim().match(FOLDER_EPISODE);
    if (season && ep) {
      return { ...up, series: true, season: Number(season[1] ?? season[2]), episode: Number(ep[1] ?? ep[2]) };
    }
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

// Keys. A generation's index is written in full before "current" names it,
// and only then are the previous generation's keys deleted, so readers
// always see one complete index and the key count stays bounded:
//   current                     {gen, hash, matchedAt}
//   synced                      counts shown on the plugin page
//   unmatched                   up to MAX_UNMATCHED paths
//   folders:<gen>               every folder, {id: {n, p}}
//   chunk:<gen>:<n>             listed videos, one chunk per listing step
//   b:<gen>:<0..BUCKETS-1>      matched titles hashed into buckets
//   titles:<gen>                the matched titles, for the catalogue lists
const bucketOf = (key: string) => {
  let h = 0;
  for (let i = 0; i < key.length; i++) h = (h * 31 + key.charCodeAt(i)) | 0;
  return Math.abs(h) % BUCKETS;
};
const titleKey = (type: string, tmdbId: number | string) => `${type}:${tmdbId}`;
const current = (ctx: PluginContext) => parse<Current | null>(ctx.ether.kv.get("current"), null);

// dropGeneration deletes every key of one generation.
function dropGeneration(ctx: PluginContext, gen: number) {
  for (const prefix of [
    `folders:${gen}`,
    `chunk:${gen}:`,
    `b:${gen}:`,
    `titles:${gen}`,
    `seen:${gen}`,
    `unmatched:${gen}`,
    `unmatchedTotal:${gen}`,
  ]) {
    for (const key of read<string[]>(ctx.ether.kv.list(prefix))) ctx.ether.kv.delete(key);
  }
}

// hashVideos fingerprints the listing (ids, names, sizes, folders), so an
// unchanged account can skip matching.
function hashVideos(h: number, videos: Video[]) {
  for (const v of videos) {
    const s = `${v[0]}/${v[1]}/${v[2]}/${v[3]};`;
    for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) | 0;
  }
  return h;
}

// listStep reads up to PAGES_PER_STEP pages and stores them as one chunk.
function listStep(ctx: PluginContext, step: Step): Step | "done" {
  const videos: Video[] = [];
  const folders = parse<Folders>(ctx.ether.kv.get(`folders:${step.gen}`), {});
  let cursor = step.cursor;
  let done = false;
  for (let pages = 0; pages < PAGES_PER_STEP; pages++) {
    const page = cursor
      ? api(ctx, "POST", "/files/list/continue", { cursor, per_page: String(PAGE) })
      : api(ctx, "GET", `/files/list?parent_id=-1&per_page=${PAGE}&file_type=FOLDER,VIDEO`);
    for (const f of (page?.files ?? []) as PutioFile[]) {
      if (f.file_type === "FOLDER") folders[String(f.id)] = { n: f.name, p: f.parent_id };
      else if (f.file_type === "VIDEO" && VIDEO.test(f.name) && !SAMPLE.test(f.name)) {
        videos.push([f.id, f.parent_id, f.name, f.size]);
      }
    }
    cursor = page?.cursor || undefined;
    if (!cursor) {
      done = true;
      break;
    }
  }
  ctx.ether.kv.put(`chunk:${step.gen}:${step.chunk}`, JSON.stringify(videos));
  ctx.ether.kv.put(`folders:${step.gen}`, JSON.stringify(folders));
  const next: Step = {
    ...step,
    chunk: step.chunk + 1,
    cursor,
    hash: hashVideos(step.hash ?? 0, videos),
    videos: (step.videos ?? 0) + videos.length,
  };
  return done ? { ...next, phase: "index", chunks: next.chunk, chunk: 0, cursor: undefined } : next;
}

// indexStep matches the videos of one chunk and merges them into the
// generation's buckets. Matching is remembered per guess across the chunks
// of one sync in "seen:<gen>".
function indexStep(ctx: PluginContext, step: Step): Step | "done" {
  const raw = ctx.ether.kv.get(`chunk:${step.gen}:${step.chunk}`);
  if (raw === null || step.chunk >= (step.chunks ?? 0)) return "done";
  const videos = parse<Video[]>(raw, []);
  const folders = parse<Folders>(ctx.ether.kv.get(`folders:${step.gen}`), {});
  const seen = new Map(parse<[string, Match | null][]>(ctx.ether.kv.get(`seen:${step.gen}`), []));
  const unmatched = parse<string[]>(ctx.ether.kv.get(`unmatched:${step.gen}`), []);
  let unmatchedTotal = Number(ctx.ether.kv.get(`unmatchedTotal:${step.gen}`) || 0);
  const touched = new Map<number, Bucket>();
  const bucket = (n: number) => {
    let b = touched.get(n);
    if (!b) {
      b = parse<Bucket>(ctx.ether.kv.get(`b:${step.gen}:${n}`), {});
      touched.set(n, b);
    }
    return b;
  };
  for (const [id, parent, name, size] of videos) {
    const path = pathOf(folders, parent);
    if (path.some((f) => EXTRAS.test(f.trim()))) continue;
    const g = identify(name, path);
    const m = match(ctx, g, seen);
    const full = [...path, name].join("/");
    if (!m) {
      unmatchedTotal++;
      if (unmatched.length < MAX_UNMATCHED) unmatched.push(full);
      continue;
    }
    const key = titleKey(m.type, m.tmdbId);
    const slot = (bucket(bucketOf(key))[key] ||= { match: m, files: [] });
    slot.files.push({
      id,
      name: releaseName(name, m, g),
      size,
      path: full,
      ...(m.type === "series" && g.season !== undefined ? { season: g.season, episode: g.episode } : {}),
    });
  }
  for (const [n, b] of touched) ctx.ether.kv.put(`b:${step.gen}:${n}`, JSON.stringify(b));
  ctx.ether.kv.put(`seen:${step.gen}`, JSON.stringify([...seen]));
  ctx.ether.kv.put(`unmatched:${step.gen}`, JSON.stringify(unmatched));
  ctx.ether.kv.put(`unmatchedTotal:${step.gen}`, String(unmatchedTotal));
  return { ...step, chunk: step.chunk + 1 };
}

// publish makes a fully indexed generation current and drops the old one.
function publish(ctx: PluginContext, step: Step, previous: Current | null, rematched: boolean) {
  const all: Match[] = [];
  for (let n = 0; n < BUCKETS; n++) {
    const b = parse<Bucket>(ctx.ether.kv.get(`b:${step.gen}:${n}`), {});
    for (const v of Object.values(b)) all.push(v.match);
  }
  ctx.ether.kv.put(`titles:${step.gen}`, JSON.stringify(all));
  const unmatched = parse<string[]>(ctx.ether.kv.get(`unmatched:${step.gen}`), []);
  const synced: Synced = {
    at: new Date().toISOString(),
    videos: step.videos ?? 0,
    movies: all.filter((t) => t.type === "movie").length,
    shows: all.filter((t) => t.type === "series").length,
    unmatched: Number(ctx.ether.kv.get(`unmatchedTotal:${step.gen}`) || 0),
  };
  ctx.ether.kv.put("unmatched", JSON.stringify(unmatched.sort()));
  ctx.ether.kv.put("synced", JSON.stringify(synced));
  const matchedAt = rematched ? Date.now() : (previous?.matchedAt ?? Date.now());
  const cur: Current = { gen: step.gen, hash: step.hash ?? 0, matchedAt, version: manifest.version };
  ctx.ether.kv.put("current", JSON.stringify(cur));
  for (const k of ["seen", "unmatched", "unmatchedTotal"]) ctx.ether.kv.delete(`${k}:${step.gen}`);
  // The listing chunks and folders are only needed while matching.
  for (const key of read<string[]>(ctx.ether.kv.list(`chunk:${step.gen}:`))) ctx.ether.kv.delete(key);
  ctx.ether.kv.delete(`folders:${step.gen}`);
  if (previous && previous.gen !== step.gen) dropGeneration(ctx, previous.gen);
}

// cleanStale removes every key of a generation that is neither current nor
// the one being built: an interrupted sync's leftovers.
function cleanStale(ctx: PluginContext, keep: number[]) {
  for (const prefix of ["folders:", "chunk:", "b:", "titles:", "seen:", "unmatched:", "unmatchedTotal:"]) {
    for (const key of read<string[]>(ctx.ether.kv.list(prefix))) {
      const gen = Number(key.slice(prefix.length).split(":")[0]);
      if (Number.isFinite(gen) && !keep.includes(gen)) ctx.ether.kv.delete(key);
    }
  }
}

// sync runs one job step. The first step lists, the following steps list
// further pages, then match one chunk each, then publish. A rate limit
// waits and resumes the same step instead of starting over.
function sync(ctx: PluginContext, continuation: unknown) {
  const prev = current(ctx);
  let step = continuation as Step | undefined;
  if (!step || (step.phase !== "list" && step.phase !== "index")) {
    const gen = Math.max(prev?.gen ?? 0, Number(ctx.ether.kv.get("lastGen") || 0)) + 1;
    ctx.ether.kv.put("lastGen", String(gen));
    cleanStale(ctx, prev ? [prev.gen] : []);
    step = { phase: "list", gen, chunk: 0 };
  }
  let next: Step | "done";
  try {
    if (step.phase === "list") {
      next = listStep(ctx, step);
      if (
        next !== "done" &&
        next.phase === "index" &&
        prev &&
        next.hash === prev.hash &&
        prev.version === manifest.version
      ) {
        // Unchanged listing and plugin version: keep the current index
        // unless it is due for a rematch.
        if (Date.now() - prev.matchedAt < REMATCH_MS) {
          dropGeneration(ctx, step.gen);
          ctx.ether.secret.delete("downloadToken");
          return { done: true, progress: `${next.videos ?? 0} videos read, unchanged` };
        }
      }
    } else {
      next = indexStep(ctx, step);
    }
  } catch (e) {
    if (e instanceof PluginHttpError && e.code === "rate_limited") {
      return { continueInMs: (e.retryAfterSeconds ?? 60) * 1000, continuation: step, progress: "Waiting for put.io" };
    }
    throw e;
  }
  if (next === "done") {
    publish(ctx, step, prev, true);
    // A changed download token (put.io rotates it when the password
    // changes) is fetched again on the next play.
    ctx.ether.secret.delete("downloadToken");
    return { done: true, progress: `${step.videos ?? 0} videos read` };
  }
  const progress =
    next.phase === "list" ? `${next.videos ?? 0} videos read` : `Matched part ${next.chunk} of ${next.chunks ?? 0}`;
  return { continueInMs: 0, continuation: next, progress };
}

function titles(ctx: PluginContext): Match[] {
  const cur = current(ctx);
  return cur ? parse<Match[]>(ctx.ether.kv.get(`titles:${cur.gen}`), []) : [];
}

function indexed(ctx: PluginContext, type: string, tmdbId: string): Entry[] {
  const cur = current(ctx);
  if (!cur) return [];
  const key = titleKey(type, tmdbId);
  return parse<Bucket>(ctx.ether.kv.get(`b:${cur.gen}:${bucketOf(key)}`), {})[key]?.files ?? [];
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
        const files = indexed(ctx, type, parts[1]).filter(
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
        const synced = parse<Synced | null>(ctx.ether.kv.get("synced"), null);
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
            unmatched: String(synced?.unmatched ?? unmatched.length),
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
