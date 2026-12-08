# put.io

This hosted source plugin turns the videos in your put.io account into Ether movies and shows. Nothing is downloaded and nothing is transcoded: when you press Play, Ether reads the original file from put.io with HTTP range requests, the same way it reads a debrid file.

## How it works

1. **Sync** (hourly, or **Sync put.io** on the plugin page) lists the whole account in one cursor walk (`GET /v2/files/list?parent_id=-1&file_type=FOLDER,VIDEO`), 1,000 files a page and 20 pages per job step, each step stored as its own chunk. Matching then runs one chunk per job step into 64 title buckets. The new index replaces the old one only once it is complete, so playback always reads a whole index and the plugin keeps a bounded number of keys whatever the account size. A listing identical to the last one skips matching (it still re-matches at least daily). A put.io rate limit pauses the job and resumes the same step.
2. Each video is named from its file name, or from its folders when the file name carries no title (`Severance/Season 1/S01E03.mkv`), and matched to one catalogue title by normalized title, kind and year. When several titles share the name, the year decides, reading up to five titles' details for years the search index lacks; among equals the catalogue's first answer wins. A show still released under an older, longer name ("Mythic Quest Ravens Banquet") matches the one show whose current name starts it. Samples, trailers and bonus-material folders are skipped. Videos that match nothing are listed on the plugin page.
3. The plugin offers two catalogue lists, **Movies on put.io** and **Shows on put.io**. Create a library from each under **Libraries** to see only what is in your account; the titles also stay playable in the regular Movies and TV Shows libraries.
4. `/stream` answers a lazy stream per matching file. On Play, `/ether/open/{id}` returns `https://api.put.io/v2/files/{id}/stream?oauth_token=<download token>`. The download token is put.io's media-only token (`GET /v2/account/info?download_token=1`), kept as a sealed plugin secret and never written to KV or a stream answer.

## Setup

Run `go run ./cmd/ether plugin check sdk/examples/putio` and `go run ./cmd/ether plugin pack -o /tmp/putio.etherpkg sdk/examples/putio`. Install the package in Server > Plugins, then paste an OAuth token into Setup. Create one under put.io's OAuth apps (app.put.io/settings/account/oauth/apps). Run **Test** and **Sync put.io**.

Run the offline tests with `node --test sdk/examples/putio/tests/plugin.test.ts` and `go test ./sdk/examples -run TestPutio`.

## Playback path

`/ether/open` answers the put.io URL, and Ether reads it with range requests on the server: clients receive Ether's own media URL and never see the token, and every byte of playback passes through the Ether server. When put.io's storage link expires, Ether re-reads the `api.put.io` link. A rotated download token (after a password change) is fetched again on the next Play.

Ether checks a plugin's lazy-stream URL against configured indexer hosts and private addresses, not against `permissions.network`; `api.put.io` and `*.put.io` are declared for the plugin's own API calls.

## Limits

- Each list syncs up to 2,000 titles (the list-source ceiling).
- Matching needs the title in Ether's catalogue and a name close to it. A file that matches nothing stays unmatched; rename it or its folder on put.io and sync again.
- Episodes need `S01E02`, `1x02`, or a `Season N` folder with a numbered file.
- The plugin page lists up to 2,000 unmatched videos and counts the rest.
- The plugin declares `ether.stremio: true`: a native plugin may otherwise not be both a stream source and a catalogue list. Ether therefore never switches it off after repeated failures (a revoked token shows as an error in plugin health instead), and the install review says it connects to the add-on it was made from.
- Bonus material in `Featurettes`, `Extras`, `Deleted Scenes` and similar folders is not offered as the title.
- The offline tests do not reach put.io. A live run against a 2.3 TB account (1,068 videos) matched 75 movies and 38 shows, and left 16 videos unmatched (home videos, a misspelled show name, and three titles the catalogue search did not return). Plex `/library/parts` range reads at a 60 GB offset returned the same bytes as put.io.
