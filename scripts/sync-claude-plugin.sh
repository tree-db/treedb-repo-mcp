#!/bin/sh
# Deterministically stage (or verify) packages/claude-treedb/ files generated
# from canonical repo-root sources:
#   - scripts/treedb-agent-hook.sh
#   - skills/{treedb-agent-memory,treedb-code-review,treedb-dependency-search,
#             treedb-doc-corpus,treedb-repo-mcp-search}
#
# Claude-only skills (packages/claude-treedb/skills/{inbox,status}) and
# plugin-only scripts are preserved untouched and verified to remain present.
#
# Usage:
#   scripts/sync-claude-plugin.sh [--check] [--root <repo-root>]
set -eu

CHECK=0
REPO_ROOT=""

usage() {
	cat >&2 <<'EOF'
Usage: scripts/sync-claude-plugin.sh [--check] [--root <repo-root>]

Options:
  --check            Verify staged files under packages/claude-treedb/ match
                     canonical sources without modifying any files.
  --root <dir>       Repository root (default: parent of scripts/).
  -h, --help         Show this help message.
EOF
}

while [ "$#" -gt 0 ]; do
	case "$1" in
	--check)
		CHECK=1
		shift
		;;
	--root)
		if [ "$#" -lt 2 ]; then
			echo "error: --root requires a directory argument" >&2
			usage
			exit 2
		fi
		REPO_ROOT="$2"
		shift 2
		;;
	--root=*)
		REPO_ROOT="${1#--root=}"
		shift
		;;
	-h|--help)
		usage
		exit 0
		;;
	*)
		echo "error: unknown argument: $1" >&2
		usage
		exit 2
		;;
	esac
done

if [ -z "$REPO_ROOT" ]; then
	REPO_ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
else
	REPO_ROOT="$(CDPATH= cd -- "$REPO_ROOT" && pwd)"
fi

PLUGIN_DIR="$REPO_ROOT/packages/claude-treedb"
CANONICAL_HOOK="$REPO_ROOT/scripts/treedb-agent-hook.sh"
STAGED_HOOK="$PLUGIN_DIR/scripts/treedb-agent-hook.sh"

SHARED_SKILLS="
treedb-agent-memory
treedb-code-review
treedb-dependency-search
treedb-doc-corpus
treedb-repo-mcp-search
"

CLAUDE_ONLY_SKILLS="
inbox
status
"

ERRORS=0
ACTIVE_TMP_DIR=""

cleanup_tmp() {
	if [ -n "$ACTIVE_TMP_DIR" ] && [ -d "$ACTIVE_TMP_DIR" ]; then
		rm -rf "$ACTIVE_TMP_DIR"
	fi
}
trap cleanup_tmp EXIT HUP INT TERM

fail() {
	echo "drift: $*" >&2
	ERRORS=$((ERRORS + 1))
}

list_canonical_entries() {
	(
		cd "$1"
		find . ! -name '.' \
			! -name '.DS_Store' \
			! -name '__pycache__' \
			! -path '*/__pycache__' \
			! -path '*/__pycache__/*' \
			! -name '*.pyc' \
			| sed 's|^\./||' | LC_ALL=C sort
	)
}

list_staged_entries() {
	(
		cd "$1"
		find . ! -name '.' | sed 's|^\./||' | LC_ALL=C sort
	)
}

copy_file_deterministic() {
	src="$1"
	dst="$2"
	mkdir -p "$(dirname -- "$dst")"
	rm -f "$dst"
	cp "$src" "$dst"
	if [ -x "$src" ]; then
		chmod 0755 "$dst"
	else
		chmod 0644 "$dst"
	fi
}

check_file_parity() {
	src="$1"
	dst="$2"
	label="$3"

	if [ ! -f "$src" ] || [ -L "$src" ]; then
		fail "canonical source missing or symlink: $src"
		return
	fi
	if [ -L "$dst" ]; then
		fail "$label is a symlink (Claude plugin validation requires regular files inside packages/claude-treedb/)"
		return
	fi
	if [ ! -f "$dst" ]; then
		fail "$label is missing (canonical: $src)"
		return
	fi
	if ! cmp -s "$src" "$dst"; then
		fail "$label differs from canonical $src"
		return
	fi
	src_exec=0
	dst_exec=0
	[ -x "$src" ] && src_exec=1
	[ -x "$dst" ] && dst_exec=1
	if [ "$src_exec" -ne "$dst_exec" ]; then
		fail "$label executable bit differs from canonical $src"
	fi
}

sync_skill() {
	skill="$1"
	src_dir="$REPO_ROOT/skills/$skill"
	dst_dir="$PLUGIN_DIR/skills/$skill"

	if [ ! -d "$src_dir" ] || [ -L "$src_dir" ]; then
		echo "error: canonical skill directory missing: $src_dir" >&2
		exit 1
	fi

	mkdir -p "$PLUGIN_DIR/skills"
	tmp_dir="$(mktemp -d "$PLUGIN_DIR/skills/.${skill}.tmp.XXXXXX")"
	ACTIVE_TMP_DIR="$tmp_dir"

	# Copy every canonical file deterministically into the temp staging dir.
	list_canonical_entries "$src_dir" | while IFS= read -r rel; do
		[ -n "$rel" ] || continue
		src_path="$src_dir/$rel"
		dst_path="$tmp_dir/$rel"
		if [ -d "$src_path" ]; then
			mkdir -p "$dst_path"
		elif [ -f "$src_path" ] && [ ! -L "$src_path" ]; then
			copy_file_deterministic "$src_path" "$dst_path"
		else
			echo "error: unsupported canonical entry (symlink or special file): $src_path" >&2
			exit 1
		fi
	done

	rm -rf "$dst_dir"
	mv "$tmp_dir" "$dst_dir"
	ACTIVE_TMP_DIR=""
}

check_skill() {
	skill="$1"
	src_dir="$REPO_ROOT/skills/$skill"
	dst_dir="$PLUGIN_DIR/skills/$skill"

	if [ ! -d "$src_dir" ] || [ -L "$src_dir" ]; then
		fail "canonical skill directory missing: $src_dir"
		return
	fi
	if [ -L "$dst_dir" ]; then
		fail "packages/claude-treedb/skills/$skill is a symlink (must be a regular directory)"
		return
	fi
	if [ ! -d "$dst_dir" ]; then
		fail "packages/claude-treedb/skills/$skill is missing"
		return
	fi

	src_list="$(list_canonical_entries "$src_dir")"
	dst_list="$(list_staged_entries "$dst_dir")"
	if [ "$src_list" != "$dst_list" ]; then
		fail "packages/claude-treedb/skills/$skill file tree differs from skills/$skill"
		return
	fi

	# Avoid subshell counter loss; disable globbing while iterating paths.
	old_ifs="$IFS"
	IFS='
'
	set -f
	for rel in $src_list; do
		[ -n "$rel" ] || continue
		src_path="$src_dir/$rel"
		dst_path="$dst_dir/$rel"
		if [ -d "$src_path" ]; then
			if [ -L "$dst_path" ] || [ ! -d "$dst_path" ]; then
				fail "packages/claude-treedb/skills/$skill/$rel is not a regular directory"
			fi
		else
			check_file_parity "$src_path" "$dst_path" "packages/claude-treedb/skills/$skill/$rel"
		fi
	done
	set +f
	IFS="$old_ifs"
}

check_claude_only_skills() {
	for skill in $CLAUDE_ONLY_SKILLS; do
		dst_file="$PLUGIN_DIR/skills/$skill/SKILL.md"
		if [ -L "$PLUGIN_DIR/skills/$skill" ] || [ -L "$dst_file" ] || [ ! -f "$dst_file" ]; then
			fail "Claude-only skill missing or symlink: packages/claude-treedb/skills/$skill/SKILL.md"
		fi
	done

	# Ensure no unexpected skill directories slipped into packages/claude-treedb/skills/.
	if [ -d "$PLUGIN_DIR/skills" ]; then
		for entry in "$PLUGIN_DIR/skills"/*; do
			[ -e "$entry" ] || [ -L "$entry" ] || continue
			base="$(basename -- "$entry")"
			allowed=0
			for s in $SHARED_SKILLS $CLAUDE_ONLY_SKILLS; do
				if [ "$base" = "$s" ]; then
					allowed=1
					break
				fi
			done
			if [ "$allowed" -eq 0 ]; then
				fail "unexpected entry in packages/claude-treedb/skills/: $base"
			fi
		done
	fi
}

if [ "$CHECK" -eq 1 ]; then
	check_file_parity "$CANONICAL_HOOK" "$STAGED_HOOK" "packages/claude-treedb/scripts/treedb-agent-hook.sh"
	for skill in $SHARED_SKILLS; do
		check_skill "$skill"
	done
	check_claude_only_skills
	if [ "$ERRORS" -gt 0 ]; then
		echo "" >&2
		echo "Claude plugin staged files are out of sync with canonical sources ($ERRORS issue(s))." >&2
		echo "Edit scripts/treedb-agent-hook.sh or skills/*, then run 'make sync-plugins' (or './scripts/sync-claude-plugin.sh')." >&2
		exit 1
	fi
	exit 0
fi

# Sync mode
if [ ! -f "$CANONICAL_HOOK" ] || [ -L "$CANONICAL_HOOK" ]; then
	echo "error: canonical hook missing: $CANONICAL_HOOK" >&2
	exit 1
fi
copy_file_deterministic "$CANONICAL_HOOK" "$STAGED_HOOK"
for skill in $SHARED_SKILLS; do
	sync_skill "$skill"
done
check_claude_only_skills
if [ "$ERRORS" -gt 0 ]; then
	exit 1
fi
