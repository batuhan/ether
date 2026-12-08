import { test } from "node:test";
import { strict as assert } from "node:assert";
import { createMockHostClient } from "../../../typescript/src/index.ts";
import { createPlugin, guess, identify } from "../plugin.ts";

const folder = (id: number, name: string, parent: number) => ({
  id,
  name,
  parent_id: parent,
  size: 0,
  file_type: "FOLDER",
});
const video = (id: number, name: string, parent: number, size = 2_000_000_000) => ({
  id,
  name,
  parent_id: parent,
  size,
  file_type: "VIDEO",
});

// Two pages of /files/list?parent_id=-1, as put.io answers a whole-account
// listing: folders and videos together, followed through the cursor.
const pages = [
  {
    files: [
      folder(10, "Arrival (2016)", 0),
      video(11, "Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-GRP.mkv", 10, 45_000_000_000),
      video(12, "Arrival.2016.Sample.mkv", 10, 50_000_000),
      folder(20, "Severance", 0),
      folder(21, "Season 1", 20),
    ],
    cursor: "next-page",
  },
  {
    files: [
      video(22, "Severance.S01E02.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", 21),
      video(23, "S01E03.mkv", 21),
      video(30, "Unknown home video.mp4", 0),
      folder(40, "Featurettes", 10),
      video(41, "Deleted Scenes.mkv", 40),
    ],
    cursor: null,
  },
];

type Plugin = ReturnType<typeof createPlugin>;

// runSync drives the sync job the way Ether does: it calls the job again
// with each answer's continuation until the job is done or fails.
async function runSync(p: Plugin) {
  let continuation: unknown;
  for (let calls = 1; calls <= 1000; calls++) {
    const r = await p.dispatch({ method: "POST", path: "/ether/job/sync", body: continuation ? { continuation } : {} });
    const body = r.body as any;
    if (r.status !== 200 || body.done || body.continueInMs === undefined) return { ...r, calls };
    continuation = body.continuation;
  }
  throw new Error("sync did not finish");
}

function host(listing = pages) {
  const requests: { url: string; method?: string; body?: string; auth?: string }[] = [];
  const h = createMockHostClient({
    secrets: new Map([["token", "oauth-secret"]]),
    catalog: new Map([
      ["a", { id: 1, title: "Arrival", type: "movie", year: 2016, tmdbId: 329865 }],
      ["b", { id: 2, title: "Severance", type: "show", year: 2022, tmdbId: 95396 }],
    ]),
    httpHandler: (req) => {
      requests.push({ url: req.url, method: req.method, body: req.body, auth: req.headers?.Authorization });
      if (req.url.includes("/account/info?download_token=1")) {
        return {
          status: 200,
          headers: {},
          body: JSON.stringify({ info: { username: "me", download_token: "dl-secret" } }),
        };
      }
      if (req.url.endsWith("/account/info")) {
        return { status: 200, headers: {}, body: JSON.stringify({ info: { username: "me" } }) };
      }
      const page = req.url.includes("/files/list/continue") ? listing[1] : listing[0];
      return { status: 200, headers: {}, body: JSON.stringify(page) };
    },
  });
  return { h, requests };
}

test("release and folder names become catalogue guesses", () => {
  assert.deepEqual(guess("Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-GRP.mkv"), {
    title: "Arrival",
    year: 2016,
    series: false,
  });
  assert.deepEqual(guess("Severance.S01E02.1080p.WEB-DL.mkv"), {
    title: "Severance",
    series: true,
    season: 1,
    episode: 2,
  });
  assert.deepEqual(guess("The Office (US) 3x07.mkv"), { title: "The Office", series: true, season: 3, episode: 7 });
  assert.deepEqual(guess("Blade Runner 2049 (2017).mkv"), { title: "Blade Runner 2049", year: 2017, series: false });
  // Title words that are also release words stay in the title.
  assert.deepEqual(guess("Charlottes.Web.2006.1080p.BluRay.mkv"), {
    title: "Charlottes Web",
    year: 2006,
    series: false,
  });
  assert.deepEqual(guess("A.Complete.Unknown.2024.2160p.WEB-DL.mkv"), {
    title: "A Complete Unknown",
    year: 2024,
    series: false,
  });
  assert.deepEqual(identify("S01E03.mkv", ["Severance", "Season 1"]), {
    title: "Severance",
    series: true,
    season: 1,
    episode: 3,
  });
  assert.deepEqual(identify("03 - Who Is Alive.mkv", ["Severance (2022)", "Season 1"]), {
    title: "Severance",
    year: 2022,
    series: true,
    season: 1,
    episode: 3,
  });
  assert.deepEqual(identify("S01E02 The Casino.mkv", ["Mythic Quest. Raven's Banquet Season 1"]), {
    title: "Mythic Quest Raven's Banquet",
    series: true,
    season: 1,
    episode: 2,
  });
  assert.equal(guess("The Rookie (2018) Season 8 S08 (1080p AMZN WEB-DL x265)").title, "The Rookie");
  // Codec and audio numbers are not episode numbers.
  assert.equal(identify("Pilot.HDTV.x264.mkv", ["Lost", "Season 1"]).episode, undefined);
  assert.equal(identify("Pilot.WEB-DL.DDP5.1.H.264.mkv", ["Lost", "Season 1"]).episode, undefined);
  assert.equal(identify("E05 Pilot.mkv", ["Lost", "Season 1"]).episode, 5);
});

test("sync lists the whole account, matches titles, and streams through put.io", async () => {
  const { h, requests } = host();
  const p = createPlugin(h);

  const done = await runSync(p);
  assert.equal((done.body as any).done, true);
  assert.match(requests[0].url, /\/files\/list\?parent_id=-1&per_page=1000&file_type=FOLDER,VIDEO$/);
  assert.equal(requests[0].auth, "Bearer oauth-secret");
  assert.equal(requests[1].method, "POST");
  assert.equal(requests[1].body, "cursor=next-page&per_page=1000");

  const movies = await p.dispatch({ path: "/catalog/movie/putio-movies.json" });
  assert.deepEqual((movies.body as any).metas, [
    { id: "tmdb:329865", type: "movie", name: "Arrival", releaseInfo: "2016" },
  ]);
  const shows = await p.dispatch({ path: "/catalog/series/putio-shows.json" });
  assert.deepEqual(
    (shows.body as any).metas.map((m: any) => m.id),
    ["tmdb:95396"],
  );

  const movie = await p.dispatch({ path: "/stream/movie/tmdb%3A329865.json" });
  const streams = (movie.body as any).streams;
  assert.equal(streams.length, 1, "the sample and the featurette are skipped");
  assert.deepEqual(streams[0].ether, {
    lazy: true,
    id: "11",
    releaseName: "Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-GRP",
    size: 45_000_000_000,
  });

  const e2 = await p.dispatch({ path: "/stream/series/tmdb%3A95396%3A1%3A2.json" });
  assert.equal((e2.body as any).streams[0].ether.id, "22");
  const e3 = await p.dispatch({ path: "/stream/series/tmdb%3A95396%3A1%3A3.json" });
  assert.equal((e3.body as any).streams[0].ether.id, "23", "a bare SxxExx file takes its show from the folder");
  assert.equal((e3.body as any).streams[0].ether.releaseName, "Severance S01E03", "and is named after it");
  const none = await p.dispatch({ path: "/stream/series/tmdb%3A95396%3A2%3A1.json" });
  assert.deepEqual((none.body as any).streams, []);

  const opened = await p.dispatch({ path: "/ether/open/11" });
  assert.equal((opened.body as any).url, "https://api.put.io/v2/files/11/stream?oauth_token=dl-secret");
  assert.equal(h.state.secrets.get("downloadToken"), "dl-secret", "the download token is sealed, not kept in KV");
  for (const [k, v] of h.state.kv)
    assert.ok(!v.includes("dl-secret") && !v.includes("oauth-secret"), `KV ${k} holds a token`);

  const page = await p.dispatch({ path: "/ether/view/library" });
  assert.equal((page.body as any).data.unmatched, "1");
  assert.equal((page.body as any).data.u0, "Unknown home video.mp4");
});

test("the key count stays bounded, and only the current generation is kept", async () => {
  const { h } = host();
  const p = createPlugin(h);
  h.state.kv.set("b:99:3", "{}"); // an interrupted older sync's bucket
  await runSync(p);
  const after1 = [...h.state.kv.keys()].sort();
  // Matching is repeated at least daily even when nothing changed.
  const current = JSON.parse(h.state.kv.get("current")!);
  h.state.kv.set("current", JSON.stringify({ ...current, matchedAt: 0 }));
  await runSync(p);
  const after2 = [...h.state.kv.keys()].sort();
  assert.ok(!after1.includes("b:99:3"), "stale generations are removed");
  assert.equal(after2.length, after1.length, "a second sync replaces the first one's keys");
  assert.ok(after2.length <= 64 + 8, `${after2.length} keys`);
  assert.ok(!after2.some((k) => k.startsWith("chunk:") || k.startsWith("folders:")), "listing chunks are dropped");
});

test("an unchanged listing keeps the index without matching again", async () => {
  const { h } = host();
  let searches = 0;
  const search = h.catalog.search;
  h.catalog.search = (...a: Parameters<typeof search>) => {
    searches++;
    return search(...a);
  };
  const p = createPlugin(h);
  await runSync(p);
  const first = searches;
  const r = await runSync(p);
  assert.match((r.body as any).progress, /unchanged/);
  assert.equal(searches, first, "no catalogue searches on an unchanged listing");
  const movie = await p.dispatch({ path: "/stream/movie/tmdb%3A329865.json" });
  assert.equal((movie.body as any).streams.length, 1);
});

test("a large account syncs in bounded steps", async () => {
  // 30 pages of 1,000 videos: two listing steps of at most 20 pages.
  const many = Array.from({ length: 30 }, (_, n) => ({
    files: Array.from({ length: 1000 }, (_, i) =>
      video(n * 1000 + i + 1, `Home.Video.${String(n * 1000 + i).padStart(6, "0")}.Clip.mp4`, 0),
    ),
    cursor: n < 29 ? `p${n + 1}` : null,
  }));
  const h = createMockHostClient({
    secrets: new Map([["token", "oauth-secret"]]),
    httpHandler: (req) => {
      const at = req.body ? Number(/cursor=p(\d+)/.exec(req.body)![1]) : 0;
      return { status: 200, headers: {}, body: JSON.stringify(many[at]) };
    },
  });
  const p = createPlugin(h);
  const r = await runSync(p);
  assert.equal((r.body as any).done, true);
  const largest = Math.max(...[...h.state.kv.values()].map((v) => v.length));
  assert.ok(largest < 2_000_000, `largest stored value ${largest} bytes`);
  const page = await p.dispatch({ path: "/ether/view/library" });
  assert.equal((page.body as any).data.unmatched, "30000", "the page counts every unmatched video");
  assert.ok(JSON.parse(h.state.kv.get("unmatched")!).length <= 2000, "but lists a bounded number");
});

test("without a token the plugin asks for setup and does not call put.io", async () => {
  const { requests } = host();
  const p = createPlugin(createMockHostClient());
  const health = await p.dispatch({ path: "/ether/health" });
  assert.equal((health.body as any).status, "attention");
  const job = await p.dispatch({ method: "POST", path: "/ether/job/sync", body: {} });
  assert.equal((job.body as any).done, true);
  assert.equal(requests.length, 0);
});

test("the hourly schedule hands the listing to a continuation job", async () => {
  const { h, requests } = host();
  const p = createPlugin(h);
  const r = await p.dispatch({ method: "POST", path: "/ether/job/refresh", body: {} });
  assert.equal((r.body as any).job, "/ether/job/sync");
  assert.equal(requests.length, 0);
});

test("a rejected token fails as auth; a rate limit waits and resumes", async () => {
  const rejected = createMockHostClient({
    secrets: new Map([["token", "oauth-secret"]]),
    httpHandler: () => ({ status: 401, headers: {}, body: "{}" }),
  });
  const r = await createPlugin(rejected).dispatch({ method: "POST", path: "/ether/job/sync", body: {} });
  assert.equal(r.status, 401);
  assert.equal((r.body as any).error.code, "auth");
  assert.ok(!JSON.stringify(r.body).includes("oauth-secret"));

  let limited = 1;
  const { h } = host();
  const handler = h.state.httpHandler;
  h.state.httpHandler = (req) => {
    if (req.url.includes("/files/list/continue") && limited-- > 0) {
      return { status: 429, headers: { "X-Ratelimit-Reset": String(Math.floor(Date.now() / 1000) + 30) }, body: "{}" };
    }
    return handler(req);
  };
  const p = createPlugin(h);
  const first = await p.dispatch({ method: "POST", path: "/ether/job/sync", body: {} });
  const body = first.body as any;
  assert.ok(body.continueInMs >= 1000 && body.continueInMs <= 300_000, `waits ${body.continueInMs} ms`);
  const done = await runSync(p);
  assert.equal((done.body as any).done, true);
  const movie = await p.dispatch({ path: "/stream/movie/tmdb%3A329865.json" });
  assert.equal((movie.body as any).streams.length, 1, "the sync resumed after the wait");
});

test("same-named titles are told apart by the year in their details", async () => {
  const h = createMockHostClient({
    secrets: new Map([["token", "oauth-secret"]]),
    catalog: new Map([
      ["a", { id: 1, title: "Ballerina", type: "movie", tmdbId: 541671 }],
      ["b", { id: 2, title: "Ballerina", type: "movie", tmdbId: 342473 }],
      // Details read with catalog.get; the mock's search matches titles by
      // substring, so these carry a title no search for "Ballerina" finds.
      ["1", { id: 1, title: "B-2025", type: "movie", year: 2025, tmdbId: 541671 }],
      ["2", { id: 2, title: "B-2016", type: "movie", year: 2016, tmdbId: 342473 }],
      ["e", { id: 5, title: "Mythic Quest", type: "show", year: 2020, tmdbId: 94951 }],
      ["c", { id: 3, title: "Search Party", type: "show", year: 2016, tmdbId: 66185 }],
      ["d", { id: 4, title: "Search Party", type: "show", year: 1999, tmdbId: 1111 }],
    ]),
    httpHandler: () => ({
      status: 200,
      headers: {},
      body: JSON.stringify({
        files: [
          video(1, "Ballerina.2025.2160p.WEB.x265.mkv", 0),
          video(2, "Search.Party.S03E01.720p.WEBRip.mkv", 0),
          video(3, "Mythic Quest Ravens Banquet S01E01.mp4", 0),
        ],
        cursor: null,
      }),
    }),
  });
  // Ether's search also finds a title whose name starts the query ("Mythic
  // Quest" for "Mythic Quest Ravens Banquet"); the mock matches substrings.
  const search = h.catalog.search;
  h.catalog.search = (q: string, limit?: number, offset?: number) =>
    q.startsWith("Mythic Quest") ? search("Mythic Quest", limit, offset) : search(q, limit, offset);
  const p = createPlugin(h);
  await runSync(p);
  const movie = await p.dispatch({ path: "/stream/movie/tmdb%3A541671.json" });
  assert.equal((movie.body as any).streams[0].ether.id, "1");
  const ep = await p.dispatch({ path: "/stream/series/tmdb%3A66185%3A3%3A1.json" });
  assert.equal((ep.body as any).streams[0].ether.id, "2", "a show named without a year takes the first one");
  const renamed = await p.dispatch({ path: "/stream/series/tmdb%3A94951%3A1%3A1.json" });
  assert.equal((renamed.body as any).streams[0].ether.id, "3", "a show's old, longer name matches its current one");
});
