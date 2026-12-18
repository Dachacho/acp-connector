#!/bin/sh
# Assembles the clickable demo: the real web UI from web/ plus the replay
# layer in site/demo/. Usage: site/demo/build.sh <out-dir>
# Run from the repo root after recording: `make demo` does both.
# DEMO_FIXTURE overrides where the recording is read from.
set -eu
out=${1:?usage: site/demo/build.sh <out-dir>}
mkdir -p "$out"
cp -R web/js web/fonts web/style.css web/icon.svg "$out/"
cp site/demo/demo.js site/demo/demo.css "$out/"
cp "${DEMO_FIXTURE:-site/demo/fixture.json}" "$out/fixture.json"
# The app serves from /; the demo lives under a sub-path, so make paths relative.
sed -e 's#href="/style.css"#href="style.css"#' \
    -e 's#src="/js/main.js"#src="js/main.js"#' \
    -e '/rel="manifest"/d' \
    -e '/rel="apple-touch-icon"/d' \
    -e 's#<script type="module" src="js/main.js"></script>#<link rel="stylesheet" href="demo.css">\n  <script src="demo.js"></script>\n  <script type="module" src="js/main.js"></script>#' \
    web/index.html > "$out/index.html"
sed -e 's#url("/fonts/#url("fonts/#g' web/style.css > "$out/style.css"
grep -q 'src="demo.js"' "$out/index.html" || { echo "build.sh: could not inject demo.js into index.html" >&2; exit 1; }
