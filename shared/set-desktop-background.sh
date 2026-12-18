#!/bin/bash
# Paint the X root window with a blue gradient so the desktop behind the browser
# is never blank. Falls back to a solid mid-gradient via xsetroot when ImageMagick
# or the geometry probe is unavailable. Runs with a timeout so a wedged X call
# can never stall wrapper startup past openbox.
set -u

# Per-stage bound. BG_TIMEOUT exists so tests can shrink it.
export TIMEOUT="${BG_TIMEOUT:-10}"
export FALLBACK="#18436d" # solid mid-gradient, matches the gradient at mid-screen
export OPENBOX_RC_XML="${OPENBOX_RC_XML:-/etc/xdg/openbox/rc.xml}"
export SKIP_SOLID_BASE="${SKIP_SOLID_BASE:-0}"

run_bg() {
    timeout -k 1 "$TIMEOUT" "$@"
}

# Paint at the root window's true size. The X screen (RANDR) can be smaller
# than the root window at boot (the dummy DDX starts at its max mode), and a
# smaller pixmap tiles across the root.
main() {
    # At boot, paint a solid base first: display's exit code is unreliable (it
    # can paint the gradient and still exit nonzero), so the fallback must not
    # clobber a successful gradient paint. On live repaints (SKIP_SOLID_BASE=1),
    # skip the upfront solid paint to avoid flashing live view, and only paint
    # the solid fallback if convert fails.
    if [ "$SKIP_SOLID_BASE" != "1" ]; then
        run_bg xsetroot -solid "$FALLBACK"
    fi

    BG="$(mktemp /tmp/desktop-background.XXXXXX.png)" || return 0
    trap 'rm -f "$BG"' EXIT INT TERM

    # The probe gets the same per-stage bound as everything else: a stalled
    # geometry probe must not hold up wrapper startup past the fallback.
    SIZE="$(run_bg xwininfo -root 2>/dev/null | awk '/^  Width:/{w=$2+0} /^  Height:/{h=$2+0} END{if (w > 0 && h > 0) printf "%dx%d\n", w, h}')"
    SIZE="${SIZE:-1920x1080}"
    W="${SIZE%x*}"
    H="${SIZE#*x}"

    DRAW_ARGS=()
    if [ -r "$OPENBOX_RC_XML" ] && [[ "$W" =~ ^[0-9]+$ ]] && [[ "$H" =~ ^[0-9]+$ ]]; then
        read -r TOP BOTTOM LEFT RIGHT < <(awk '
            { doc = doc "\n" $0 }
            END {
                gsub(/<!--([^-]|-[^-])*-->/, "", doc)
                if (match(doc, /<margins>.*<\/margins>/)) {
                    block = substr(doc, RSTART, RLENGTH)
                    if (match(block, /<top>[0-9]+<\/top>/)) {
                        s = substr(block, RSTART, RLENGTH); gsub(/[^0-9]/, "", s); top = s + 0
                    }
                    if (match(block, /<bottom>[0-9]+<\/bottom>/)) {
                        s = substr(block, RSTART, RLENGTH); gsub(/[^0-9]/, "", s); bottom = s + 0
                    }
                    if (match(block, /<left>[0-9]+<\/left>/)) {
                        s = substr(block, RSTART, RLENGTH); gsub(/[^0-9]/, "", s); left = s + 0
                    }
                    if (match(block, /<right>[0-9]+<\/right>/)) {
                        s = substr(block, RSTART, RLENGTH); gsub(/[^0-9]/, "", s); right = s + 0
                    }
                }
                printf "%d %d %d %d\n", top+0, bottom+0, left+0, right+0
            }
        ' "$OPENBOX_RC_XML" 2>/dev/null)
        TOP="${TOP:-0}"
        BOTTOM="${BOTTOM:-0}"
        LEFT="${LEFT:-0}"
        RIGHT="${RIGHT:-0}"
        if [ "$((TOP + BOTTOM))" -lt "$H" ] && [ "$((LEFT + RIGHT))" -lt "$W" ]; then
            if [ "$TOP" -gt 0 ]; then
                DRAW_ARGS+=(-fill '#1d1d1d' -draw "rectangle 0,0 $((W - 1)),$((TOP - 1))")
            fi
            if [ "$LEFT" -gt 0 ]; then
                DRAW_ARGS+=(-fill '#181818' -draw "rectangle 0,${TOP} $((LEFT - 1)),$((H - BOTTOM - 1))")
            fi
            if [ "$BOTTOM" -gt 0 ]; then
                DRAW_ARGS+=(-fill '#1e242b' -draw "rectangle 0,$((H - BOTTOM)) $((W - 1)),$((H - 1))")
            fi
            if [ "$RIGHT" -gt 0 ]; then
                DRAW_ARGS+=(-fill '#181818' -draw "rectangle $((W - RIGHT)),${TOP} $((W - 1)),$((H - BOTTOM - 1))")
            fi
        fi
    fi

    if run_bg convert -size "$SIZE" gradient:'#123250'-'#1a4a79' "${DRAW_ARGS[@]}" "$BG"; then
        # display may exit nonzero after a successful paint; propagate definite
        # timeout/kill statuses (124/137) so live repaints retry on timeout.
        run_bg display -window root "$BG"
        disp_rc=$?
        if [ "$disp_rc" -eq 124 ] || [ "$disp_rc" -eq 137 ]; then
            return 1
        elif [ "$disp_rc" -ne 0 ]; then
            echo "set-desktop-background: display exited nonzero (paint may still have landed)" >&2
        fi
    elif [ "$SKIP_SOLID_BASE" = "1" ]; then
        run_bg xsetroot -solid "$FALLBACK"
        return 1
    fi
}

# timeout execs a binary, so main and run_bg have to be exported into a child
# bash. Every stage is individually bounded, and the whole operation is bounded
# outright so a pathologically slow environment cannot stall wrapper startup
# no matter which stage wedges.
export -f run_bg main
timeout -k 2 "$((TIMEOUT * 3 + 5))" bash -c main
rc=$?
if [ "$SKIP_SOLID_BASE" = "1" ]; then
    exit "$rc"
fi
exit 0
