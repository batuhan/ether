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

function host() {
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
      const page = req.url.includes("/files/list/continue") ? pages[1] : pages[0];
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
});

test("sync lists the whole account, matches titles, and streams through put.io", async () => {
  const { h, requests } = host();
  const p = createPlugin(h);

  const first = await p.dispatch({ method: "POST", path: "/ether/job/sync", body: {} });
  assert.equal((first.body as any).done, true);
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
  assert.equal(streams.length, 1, "the sample file is skipped");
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

test("a stale index entry is removed on the next sync", async () => {
  const { h } = host();
  const p = createPlugin(h);
  h.state.kv.set("index:movie:1", JSON.stringify({ files: [{ id: 1 }] }));
  await p.dispatch({ method: "POST", path: "/ether/job/sync", body: {} });
  assert.equal(h.state.kv.has("index:movie:1"), false);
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

test("a rejected token and a rate limit are reported as auth and rate_limited", async () => {
  for (const [status, code] of [
    [401, "auth"],
    [429, "rate_limited"],
  ] as const) {
    const h = createMockHostClient({
      secrets: new Map([["token", "oauth-secret"]]),
      httpHandler: () => ({ status, headers: {}, body: "{}" }),
    });
    const r = await createPlugin(h).dispatch({ method: "POST", path: "/ether/job/sync", body: {} });
    assert.equal(r.status, status);
    assert.equal((r.body as any).error.code, code);
    assert.ok(!JSON.stringify(r.body).includes("oauth-secret"));
  }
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
        files: [video(1, "Ballerina.2025.2160p.WEB.x265.mkv", 0), video(2, "Search.Party.S03E01.720p.WEBRip.mkv", 0)],
        cursor: null,
      }),
    }),
  });
  const p = createPlugin(h);
  await p.dispatch({ method: "POST", path: "/ether/job/sync", body: {} });
  const movie = await p.dispatch({ path: "/stream/movie/tmdb%3A541671.json" });
  assert.equal((movie.body as any).streams[0].ether.id, "1");
  const ep = await p.dispatch({ path: "/stream/series/tmdb%3A66185%3A3%3A1.json" });
  assert.equal(
    (ep.body as any).streams[0].ether.id,
    "2",
    "a show named without a year takes the first, most popular one",
  );
});
