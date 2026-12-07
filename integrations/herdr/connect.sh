#!/usr/bin/env bash

tentaicle=${TENTAICLE_BIN:-tentaicle}
machine=${TENTAICLE_MACHINE:-}

pause_after_error() {
    if [[ -t 0 ]]; then
        read -r -p 'Press Enter to close this pane. ' _
    fi
}

if ! command -v "$tentaicle" >/dev/null; then
    printf 'Install tentaicle on PATH or set TENTAICLE_BIN to its full path.\n' >&2
    pause_after_error
    exit 127
fi

if [[ -z $machine ]]; then
    if ! inventory=$("$tentaicle" machines); then
        printf 'Run tentaicle login in a local terminal if this device needs approval.\n' >&2
        pause_after_error
        exit 1
    fi

    available=()
    # The CLI prints tab-separated machine name, status, and mode.
    while IFS=$'\t' read -r name status mode; do
        if [[ $status == online && $mode == terminal ]]; then
            available+=("$name")
        fi
    done <<< "$inventory"

    if (( ${#available[@]} == 0 )); then
        printf '%s\n\nNo idle remote terminals.\n' "$inventory"
        pause_after_error
        exit 1
    fi

    PS3='Remote number (Ctrl-D to cancel): '
    select machine in "${available[@]}"; do
        if [[ -n $machine ]]; then
            break
        fi
        printf 'Choose a number from the list.\n' >&2
    done
    [[ -n $machine ]] || exit 0
fi

if [[ -n ${HERDR_PANE_ID:-} ]]; then
    "${HERDR_BIN_PATH:-herdr}" pane report-metadata "$HERDR_PANE_ID" \
        --source tentaicle.remote --display-agent "$machine" >/dev/null 2>&1 || true
fi

"$tentaicle" connect "$machine"
status=$?
if (( status != 0 )); then
    pause_after_error
fi
exit "$status"
