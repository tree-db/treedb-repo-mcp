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
ACTIVE_TMP_FILE=""
PENDING_BACKUP_WRAP=""
PENDING_BACKUP_DIR=""
PENDING_DST_DIR=""
WORK_TMP_DIR=""
LOCK_DIR=""
LOCK_HELD=0
PENDING_SIGNAL=""

cleanup_tmp() {
	cleanup_rc=0
	set +e

	# Restore a live staged skill from its backup sibling if replacement
	# failed or was interrupted before the replacement was published.
	if [ -n "$PENDING_BACKUP_DIR" ] && [ -n "$PENDING_DST_DIR" ]; then
		if [ -e "$PENDING_BACKUP_DIR" ] || [ -L "$PENDING_BACKUP_DIR" ]; then
			if [ ! -e "$PENDING_DST_DIR" ] && [ ! -L "$PENDING_DST_DIR" ]; then
				if ! mv "$PENDING_BACKUP_DIR" "$PENDING_DST_DIR"; then
					echo "warning: failed to restore backup $PENDING_BACKUP_DIR to $PENDING_DST_DIR" >&2
					cleanup_rc=1
				fi
			fi
		fi
	fi
	if [ -n "$PENDING_BACKUP_WRAP" ] && [ -d "$PENDING_BACKUP_WRAP" ]; then
		if [ -z "$PENDING_BACKUP_DIR" ] || { [ ! -e "$PENDING_BACKUP_DIR" ] && [ ! -L "$PENDING_BACKUP_DIR" ]; }; then
			if ! rm -rf "$PENDING_BACKUP_WRAP"; then
				echo "warning: failed to remove backup wrapper $PENDING_BACKUP_WRAP" >&2
				cleanup_rc=1
			fi
		fi
	fi
	PENDING_BACKUP_WRAP=""
	PENDING_BACKUP_DIR=""
	PENDING_DST_DIR=""

	if [ -n "$ACTIVE_TMP_FILE" ] && { [ -e "$ACTIVE_TMP_FILE" ] || [ -L "$ACTIVE_TMP_FILE" ]; }; then
		if ! rm -f "$ACTIVE_TMP_FILE"; then
			echo "warning: failed to remove temporary file $ACTIVE_TMP_FILE" >&2
			cleanup_rc=1
		fi
	fi
	ACTIVE_TMP_FILE=""

	if [ -n "$ACTIVE_TMP_DIR" ] && [ -d "$ACTIVE_TMP_DIR" ]; then
		if ! rm -rf "$ACTIVE_TMP_DIR"; then
			echo "warning: failed to remove temporary directory $ACTIVE_TMP_DIR" >&2
			cleanup_rc=1
		fi
	fi
	ACTIVE_TMP_DIR=""

	if [ -n "$WORK_TMP_DIR" ] && [ -d "$WORK_TMP_DIR" ]; then
		if ! rm -rf "$WORK_TMP_DIR"; then
			echo "warning: failed to remove scratch directory $WORK_TMP_DIR" >&2
			cleanup_rc=1
		fi
	fi
	WORK_TMP_DIR=""

	# Release the per-plugin lock only after rollback and cleanup attempts finish.
	if [ "$LOCK_HELD" -eq 1 ] && [ -n "$LOCK_DIR" ]; then
		if ! rmdir "$LOCK_DIR"; then
			echo "warning: failed to release lock $LOCK_DIR" >&2
			cleanup_rc=1
		fi
		LOCK_HELD=0
	fi

	return "$cleanup_rc"
}

defer_signal() {
	if [ -z "$PENDING_SIGNAL" ]; then
		PENDING_SIGNAL="$1"
	fi
}

install_signal_traps() {
	trap 'on_signal HUP' HUP
	trap 'on_signal INT' INT
	trap 'on_signal TERM' TERM
}

acquire_sync_lock() {
	if [ ! -d "$PLUGIN_DIR" ]; then
		mkdir -p "$PLUGIN_DIR"
		chmod 0755 "$PLUGIN_DIR"
	fi
	LOCK_DIR="$PLUGIN_DIR/.sync-claude-plugin.lock"
	# Defer signal termination across mkdir + LOCK_HELD=1 so a winning process
	# never exits leaving a newly created lock behind.
	PENDING_SIGNAL=""
	trap 'defer_signal HUP' HUP
	trap 'defer_signal INT' INT
	trap 'defer_signal TERM' TERM
	if mkdir "$LOCK_DIR" 2>/dev/null; then
		LOCK_HELD=1
	fi
	install_signal_traps
	if [ -n "$PENDING_SIGNAL" ]; then
		on_signal "$PENDING_SIGNAL"
	fi
	if [ "$LOCK_HELD" -ne 1 ]; then
		echo "error: another sync-claude-plugin.sh process holds lock $LOCK_DIR (if no sync is running, remove it and retry)" >&2
		exit 1
	fi
}

on_exit() {
	exit_rc="$?"
	set +e
	trap - EXIT
	cleanup_tmp
	cleanup_status="$?"
	if [ "$exit_rc" -ne 0 ]; then
		exit "$exit_rc"
	fi
	exit "$cleanup_status"
}

on_signal() {
	sig="$1"
	set +e
	trap - EXIT HUP INT TERM
	cleanup_tmp || true
	case "$sig" in
	HUP) exit 129 ;;
	INT) exit 130 ;;
	TERM) exit 143 ;;
	*) exit 1 ;;
	esac
}

trap on_exit EXIT
install_signal_traps

WORK_TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/sync-claude-plugin.XXXXXX")"

fail() {
	echo "drift: $*" >&2
	ERRORS=$((ERRORS + 1))
}

check_dir_not_symlink() {
	path="$1"
	label="$2"
	require_exists="$3"
	if [ -L "$path" ]; then
		fail "$label is a symlink (symlinks are not permitted in canonical or plugin directory paths)"
		return 1
	fi
	if [ -e "$path" ]; then
		if [ ! -d "$path" ]; then
			fail "$label exists and is not a directory"
			return 1
		fi
	elif [ "$require_exists" -eq 1 ]; then
		fail "$label directory is missing"
		return 1
	fi
	return 0
}

validate_base_dirs() {
	base_ok=1
	check_dir_not_symlink "$REPO_ROOT/scripts" "scripts" 1 || base_ok=0
	check_dir_not_symlink "$REPO_ROOT/skills" "skills" 1 || base_ok=0
	check_dir_not_symlink "$REPO_ROOT/packages" "packages" "$CHECK" || base_ok=0
	check_dir_not_symlink "$PLUGIN_DIR" "packages/claude-treedb" "$CHECK" || base_ok=0
	check_dir_not_symlink "$PLUGIN_DIR/scripts" "packages/claude-treedb/scripts" "$CHECK" || base_ok=0
	check_dir_not_symlink "$PLUGIN_DIR/skills" "packages/claude-treedb/skills" "$CHECK" || base_ok=0
	[ "$base_ok" -eq 1 ]
}

# Enumerate entries without pipes so find/sed/sort failures are never masked.
write_entry_list() {
	mode="$1"
	dir="$2"
	out_file="$3"
	raw_file="${out_file}.raw"
	stripped_file="${out_file}.stripped"

	if [ "$mode" = "canonical" ]; then
		if ! (
			cd "$dir" && find . ! -name '.' \
				! -name '.DS_Store' \
				! -name '__pycache__' \
				! -path '*/__pycache__' \
				! -path '*/__pycache__/*' \
				! -name '*.pyc'
		) >"$raw_file"; then
			rm -f "$raw_file" "$stripped_file" "$out_file"
			return 1
		fi
	else
		if ! (cd "$dir" && find . ! -name '.') >"$raw_file"; then
			rm -f "$raw_file" "$stripped_file" "$out_file"
			return 1
		fi
	fi

	if ! sed 's|^\./||' <"$raw_file" >"$stripped_file"; then
		rm -f "$raw_file" "$stripped_file" "$out_file"
		return 1
	fi
	if ! LC_ALL=C sort <"$stripped_file" >"$out_file"; then
		rm -f "$raw_file" "$stripped_file" "$out_file"
		return 1
	fi
	rm -f "$raw_file" "$stripped_file"
	return 0
}

# Atomically publish a file via a sibling temp file so the destination is never
# missing or truncated if copy or chmod fails.
copy_file_deterministic() {
	src="$1"
	dst="$2"
	dst_parent="$(dirname -- "$dst")"
	dst_base="$(basename -- "$dst")"
	if [ -L "$dst_parent" ]; then
		echo "error: refusing to write through symlinked directory: $dst_parent" >&2
		exit 1
	fi
	if [ -L "$dst" ] || [ -d "$dst" ]; then
		echo "error: refusing to publish file over directory or symlink destination: $dst" >&2
		exit 1
	fi
	if [ ! -d "$dst_parent" ]; then
		mkdir -p "$dst_parent"
		chmod 0755 "$dst_parent"
	fi
	tmp_file="$(mktemp "$dst_parent/.${dst_base}.tmp.XXXXXX")"
	ACTIVE_TMP_FILE="$tmp_file"
	cp "$src" "$tmp_file"
	if [ -x "$src" ]; then
		chmod 0755 "$tmp_file"
	else
		chmod 0644 "$tmp_file"
	fi
	mv -f "$tmp_file" "$dst"
	ACTIVE_TMP_FILE=""
}

check_file_parity() {
	src="$1"
	dst="$2"
	label="$3"

	if [ -L "$src" ] || [ ! -f "$src" ]; then
		fail "canonical source missing or symlink: $src"
		return
	fi
	if [ -L "$dst" ]; then
		fail "$label is a symlink (Claude plugin validation requires regular files inside packages/claude-treedb/)"
		return
	fi
	if [ -d "$dst" ]; then
		fail "$label is a directory (expected a regular file matching $src)"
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

	if [ -L "$src_dir" ] || [ ! -d "$src_dir" ]; then
		echo "error: canonical skill directory missing or symlink: $src_dir" >&2
		exit 1
	fi

	list_file="$WORK_TMP_DIR/sync_${skill}.list"
	if ! write_entry_list canonical "$src_dir" "$list_file"; then
		echo "error: failed to enumerate canonical skill directory: $src_dir" >&2
		exit 1
	fi

	if [ ! -d "$PLUGIN_DIR/skills" ]; then
		mkdir -p "$PLUGIN_DIR/skills"
		chmod 0755 "$PLUGIN_DIR/skills"
	fi
	tmp_dir="$(mktemp -d "$PLUGIN_DIR/skills/.${skill}.tmp.XXXXXX")"
	ACTIVE_TMP_DIR="$tmp_dir"

	# Consume completed listing without pipes; check -L before -d so directory
	# symlinks are rejected instead of staged as empty directories.
	while IFS= read -r rel; do
		[ -n "$rel" ] || continue
		src_path="$src_dir/$rel"
		dst_path="$tmp_dir/$rel"
		if [ -L "$src_path" ]; then
			echo "error: unsupported canonical symlink: $src_path" >&2
			exit 1
		elif [ -d "$src_path" ]; then
			mkdir -p "$dst_path"
			chmod 0755 "$dst_path"
		elif [ -f "$src_path" ]; then
			copy_file_deterministic "$src_path" "$dst_path"
		else
			echo "error: unsupported canonical entry (special file): $src_path" >&2
			exit 1
		fi
	done <"$list_file"

	# Explicitly set 0755 on the staged skill root (mktemp -d uses 0700)
	# before publishing.
	chmod 0755 "$tmp_dir"

	# Preserve the previous live skill in a sibling backup wrapper until the
	# new tree is published so rename failure or interruption rolls back cleanly.
	backup_wrap=""
	backup_dir=""
	if [ -e "$dst_dir" ] || [ -L "$dst_dir" ]; then
		backup_wrap="$(mktemp -d "$PLUGIN_DIR/skills/.${skill}.bak.XXXXXX")"
		backup_dir="$backup_wrap/$skill"
		PENDING_BACKUP_WRAP="$backup_wrap"
		PENDING_BACKUP_DIR="$backup_dir"
		PENDING_DST_DIR="$dst_dir"
		mv "$dst_dir" "$backup_dir"
	fi

	if [ -e "$dst_dir" ] || [ -L "$dst_dir" ]; then
		echo "error: refusing to publish staged skill into existing destination: $dst_dir" >&2
		exit 1
	fi

	if ! mv "$tmp_dir" "$dst_dir"; then
		echo "error: failed to publish staged skill directory: $dst_dir" >&2
		exit 1
	fi

	# Published: disarm rollback and remove the superseded backup wrapper.
	ACTIVE_TMP_DIR=""
	PENDING_BACKUP_DIR=""
	PENDING_DST_DIR=""
	if [ -n "$backup_wrap" ]; then
		rm -rf "$backup_wrap"
		PENDING_BACKUP_WRAP=""
	fi
}

check_skill() {
	skill="$1"
	src_dir="$REPO_ROOT/skills/$skill"
	dst_dir="$PLUGIN_DIR/skills/$skill"

	if [ -L "$src_dir" ] || [ ! -d "$src_dir" ]; then
		fail "canonical skill directory missing or symlink: $src_dir"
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

	src_list_file="$WORK_TMP_DIR/check_src_${skill}.list"
	dst_list_file="$WORK_TMP_DIR/check_dst_${skill}.list"
	if ! write_entry_list canonical "$src_dir" "$src_list_file"; then
		fail "failed to enumerate canonical directory skills/$skill"
		return
	fi
	if ! write_entry_list staged "$dst_dir" "$dst_list_file"; then
		fail "failed to enumerate staged directory packages/claude-treedb/skills/$skill"
		return
	fi
	if ! cmp -s "$src_list_file" "$dst_list_file"; then
		fail "packages/claude-treedb/skills/$skill file tree differs from skills/$skill"
		return
	fi

	while IFS= read -r rel; do
		[ -n "$rel" ] || continue
		src_path="$src_dir/$rel"
		dst_path="$dst_dir/$rel"
		if [ -L "$src_path" ]; then
			fail "canonical entry is a symlink: skills/$skill/$rel"
		elif [ -L "$dst_path" ]; then
			fail "packages/claude-treedb/skills/$skill/$rel is a symlink (must not be a symlink)"
		elif [ -d "$src_path" ]; then
			if [ ! -d "$dst_path" ]; then
				fail "packages/claude-treedb/skills/$skill/$rel is not a regular directory"
			fi
		elif [ -f "$src_path" ]; then
			check_file_parity "$src_path" "$dst_path" "packages/claude-treedb/skills/$skill/$rel"
		else
			fail "unsupported canonical entry (special file): skills/$skill/$rel"
		fi
	done <"$src_list_file"
}

check_claude_only_skills() {
	for skill in $CLAUDE_ONLY_SKILLS; do
		dst_dir="$PLUGIN_DIR/skills/$skill"
		dst_file="$dst_dir/SKILL.md"
		if [ -L "$dst_dir" ] || [ ! -d "$dst_dir" ] || [ -L "$dst_file" ] || [ ! -f "$dst_file" ]; then
			fail "Claude-only skill missing or symlink: packages/claude-treedb/skills/$skill/SKILL.md"
		fi
	done

	# Ensure no unexpected skill directories slipped into packages/claude-treedb/skills/.
	if [ -d "$PLUGIN_DIR/skills" ] && [ ! -L "$PLUGIN_DIR/skills" ]; then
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

if ! validate_base_dirs; then
	if [ "$CHECK" -eq 1 ]; then
		echo "" >&2
		echo "Claude plugin staged files failed base directory validation ($ERRORS issue(s))." >&2
		echo "Edit scripts/treedb-agent-hook.sh or skills/*, then run 'make sync-plugins' (or './scripts/sync-claude-plugin.sh')." >&2
	fi
	exit 1
fi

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
if [ -L "$CANONICAL_HOOK" ] || [ ! -f "$CANONICAL_HOOK" ]; then
	echo "error: canonical hook missing or symlink: $CANONICAL_HOOK" >&2
	exit 1
fi
acquire_sync_lock
copy_file_deterministic "$CANONICAL_HOOK" "$STAGED_HOOK"
for skill in $SHARED_SKILLS; do
	sync_skill "$skill"
done
check_claude_only_skills
if [ "$ERRORS" -gt 0 ]; then
	exit 1
fi
