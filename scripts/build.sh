#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
OUTPUT="${OUTPUT:-$ROOT/bin/agy-acp-proxy}"
BUILD_WEB=1
INSTALL_WEB=1
BUILD_GO=1

usage() {
	cat <<'EOF'
Usage: scripts/build.sh [options]

Builds the dashboard (web/ -> internal/webui/dist) and the agy-acp-proxy binary.

Options:
  -o, --output PATH   Write the binary to PATH (default: bin/agy-acp-proxy)
      --skip-web      Do not build the dashboard
      --web-only      Build the dashboard only; do not build the Go binary
      --no-install    Skip `npm ci`; use existing web/node_modules
  -h, --help          Show this help

Environment:
  GO                  Go binary to use (default: /opt/go/bin/go if present, else go)
  OUTPUT              Default output path when --output is not given

Examples:
  scripts/build.sh
  scripts/build.sh --skip-web
  scripts/build.sh --no-install -o /tmp/agy-acp-proxy
EOF
}

die() {
	echo "error: $*" >&2
	exit 1
}

need_arg() {
	(($# >= 2)) || die "$1 requires an argument"
}

while (($# > 0)); do
	case "$1" in
	-o | --output)
		need_arg "$@"
		OUTPUT="$2"
		shift 2
		;;
	--skip-web)
		BUILD_WEB=0
		shift
		;;
	--web-only)
		BUILD_GO=0
		shift
		;;
	--no-install)
		INSTALL_WEB=0
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	-*)
		die "unknown option: $1 (try --help)"
		;;
	*)
		die "unexpected argument: $1 (try --help)"
		;;
	esac
done

if ((BUILD_WEB == 0 && BUILD_GO == 0)); then
	die "--skip-web and --web-only cannot be used together"
fi

if [[ "$OUTPUT" != /* ]]; then
	OUTPUT="$PWD/$OUTPUT"
fi

resolve_go() {
	if [[ -n "${GO:-}" ]]; then
		if command -v "$GO" >/dev/null 2>&1 || [[ -x "$GO" ]]; then
			printf '%s\n' "$GO"
			return
		fi
		die "GO=$GO is not executable"
	fi
	if [[ -x /opt/go/bin/go ]]; then
		printf '%s\n' /opt/go/bin/go
		return
	fi
	if command -v go >/dev/null 2>&1; then
		command -v go
		return
	fi
	die "Go not found (set GO or add go to PATH)"
}

if ((BUILD_WEB)); then
	if ! command -v npm >/dev/null 2>&1 && [[ -x /opt/node/bin/npm ]]; then
		export PATH="/opt/node/bin:$PATH"
	fi
	command -v npm >/dev/null 2>&1 || die "npm not found (required for the dashboard build)"
	command -v node >/dev/null 2>&1 || die "node not found (required for the dashboard build)"

	echo "==> Building dashboard"
	(
		cd "$ROOT/web"
		if ((INSTALL_WEB)); then
			npm ci --prefer-offline --no-audit --no-fund
		elif [[ ! -d node_modules ]]; then
			die "web/node_modules is missing; rerun without --no-install"
		fi
		npm run build
	)
fi

if ((BUILD_GO)); then
	GO_BIN="$(resolve_go)"
	mkdir -p -- "$(dirname -- "$OUTPUT")"
	echo "==> Building $OUTPUT with $GO_BIN"
	(
		cd "$ROOT"
		"$GO_BIN" build -trimpath -o "$OUTPUT" ./cmd/agy-acp-proxy
	)
	echo "Built $OUTPUT"
fi
