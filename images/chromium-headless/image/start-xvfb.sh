#!/bin/bash

set -o pipefail -o errexit -o nounset

DISPLAY="${DISPLAY:-:1}"
WIDTH="${WIDTH:-1920}"
HEIGHT="${HEIGHT:-1080}"
DPI="${DPI:-96}"

echo "Starting Xvfb on ${DISPLAY} with ${WIDTH}x${HEIGHT}x24, DPI ${DPI}"

# SwiftShader needs the filesystem socket when Chromium runs in a separate network namespace.
exec Xvfb "$DISPLAY" -ac -screen 0 "${WIDTH}x${HEIGHT}x24" -retro -dpi "$DPI" -nolisten tcp
