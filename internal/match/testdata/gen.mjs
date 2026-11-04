// Regenerates golden.json.gz from the Shelf web app's util.js (the original implementation of these rules).
//   node gen.mjs /path/to/shelf/src/lib/server/util.js inputs.json > golden.json && gzip -9 golden.json
// inputs.json: {"recs": [{"title","subtitle","series_pos","author"}...], "pairs": [[i,j]...], "authors": [[a,b]...]}
import fs from 'node:fs';
import { pathToFileURL } from 'node:url';
const u = await import(pathToFileURL(process.argv[2]).href);
const inp = JSON.parse(fs.readFileSync(process.argv[3], 'utf8'));
const recs = inp.recs;
const out = {
  recs,
  titleKey: recs.map((r) => u.titleKey(r.title)),
  tw: recs.map((r) => u.tw(r.title)),
  isBundle: recs.map((r) => u.isBundle(r.title)),
  isCombo: recs.map((r) => u.isCombo(r.title)),
  pairs: inp.pairs.map(([i, j]) => {
    const a = recs[i], b = recs[j];
    return [i, j, u.sameWork(a, b), u.sameTitleLoose(a, b), u.sameAuthorish(a.author, b.author), u.nearTwin(u.tw(a.title), u.tw(b.title))];
  }),
  authors: inp.authors.map(([a, b]) => [a, b, u.sameAuthorish(a, b)]),
};
process.stdout.write(JSON.stringify(out));
