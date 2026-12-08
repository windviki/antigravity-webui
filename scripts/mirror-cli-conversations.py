#!/usr/bin/env python3
"""Mirror the conversations of an Antigravity CLI install into the WebUI's data
directory, so that the official hub WebUI can list and open them.

    scripts/mirror-cli-conversations.py [--source DIR] [--dest DIR] [--state FILE] [--skip ID ...] [--dry-run] [--json]

The hub's language_server already indexes the CLI's conversation summaries by
itself (it tags them as coming from the CLI) but it only loads a conversation's
content from its own data directory, so a CLI conversation ends in "data not
found" until a copy of its file exists there.  This script keeps such copies up
to date:

* The CLI directory is only ever read.  Each conversation is copied through
  SQLite's online backup API, which yields a consistent snapshot even while a
  CLI session is still appending to the file.
* A copy is installed by renaming a finished snapshot over the old one, so the
  WebUI never sees a half-written conversation.
* A copy that the WebUI itself has extended (a conversation continued from the
  browser) is left alone: the CLI never sees those turns, and overwriting them
  with the CLI's version would throw the user's work away.  Such conversations
  are reported as conflicts and stop following the CLI.
* A copy that some process is writing to at that moment (or that is listed with
  --skip, e.g. because a turn is running in the WebUI) is left for the next run.

The exit status is 0 when the run completed (conflicts and skipped files are
normal outcomes) and 2 when the run itself failed.
"""
import argparse
import fcntl
import hashlib
import json
import os
import shutil
import sqlite3
import sys
import tempfile
import time

DEFAULT_SOURCE = "~/.gemini/antigravity-cli/conversations"
DEFAULT_DEST = "~/.gemini/antigravity/conversations"
DEFAULT_STATE = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                             ".runtime", "cli-mirror-state.json")
LOCK_TIMEOUT_S = 0.3


def is_sqlite(path):
    try:
        with open(path, "rb") as f:
            return f.read(16) == b"SQLite format 3\x00"
    except OSError:
        return False


def is_regular_file(path):
    return os.path.isfile(path) and not os.path.islink(path)


def sha256_of(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def sidecars(path):
    """Files SQLite keeps next to a database while some process has it open."""
    return [path + ext for ext in ("-wal", "-shm") if os.path.lexists(path + ext)]


def remove(path):
    try:
        os.remove(path)
    except FileNotFoundError:
        pass


def stat_key(path):
    try:
        st = os.stat(path)
    except OSError:
        return None
    return [st.st_size, st.st_mtime_ns]


def source_key(src):
    """Cheap change detector: sizes and mtimes of the database and its WAL."""
    return [stat_key(src), stat_key(src + "-wal")]


def backup_into(src, tmp):
    """Snapshot src into tmp through SQLite's online backup API."""
    con = sqlite3.connect("file:%s?mode=ro" % src.replace("?", "%3f"), uri=True, timeout=10)
    try:
        out = sqlite3.connect(tmp)
        try:
            con.backup(out)
        finally:
            out.close()
    finally:
        con.close()
    os.chmod(tmp, 0o600)


def snapshot(src, tmp):
    """Copy a possibly live SQLite database into tmp as a consistent snapshot.

    The CLI directory is not ours to write to, not even with the -wal/-shm files
    SQLite creates next to a database it opens.  So while a session has the file
    open (its -shm exists) the file is read through SQLite's online backup API,
    which takes part in the session's locking and yields a consistent snapshot
    even as the session appends to the file.  Otherwise the file is static: it
    is read byte by byte, and only the copy is ever opened with SQLite.
    """
    if os.path.lexists(src + "-shm"):
        backup_into(src, tmp)
        return
    directory, name = os.path.dirname(src), os.path.basename(src)
    wal = os.path.lexists(src + "-wal")  # left behind by an interrupted session
    names = [name, name + "-wal"] if wal else [name]
    before = [stat_key(os.path.join(directory, n)) for n in names]
    scratch = tempfile.mkdtemp(prefix=".cli-mirror-", dir=os.path.dirname(tmp))
    try:
        for n in names:
            with open(os.path.join(directory, n), "rb") as f, open(os.path.join(scratch, n), "wb") as g:
                shutil.copyfileobj(f, g)
        after = [stat_key(os.path.join(directory, n)) for n in names]
        if after != before or os.path.lexists(src + "-shm") or os.path.lexists(src + "-wal") != wal:
            # Opened or written while it was being read: read it properly.
            backup_into(src, tmp)
        else:
            backup_into(os.path.join(scratch, name), tmp)
    finally:
        shutil.rmtree(scratch, ignore_errors=True)


def fingerprint(rows):
    return hashlib.sha256(repr(rows).encode()).hexdigest()


def profile_snapshot(tmp):
    """(step count, fingerprint of the steps) of a finished snapshot."""
    con = sqlite3.connect("file:%s?mode=ro&immutable=1" % tmp.replace("?", "%3f"), uri=True, timeout=10)
    try:
        rows = con.execute("select * from steps order by idx").fetchall()
        return len(rows), fingerprint(rows)
    finally:
        con.close()


def profile_copy(target):
    """(step count, fingerprint of the steps) of the WebUI's copy, or None.

    The database's write lock is taken for an instant first: if another process
    is writing, or the file is not a usable database, the copy must be left
    alone.
    """
    try:
        con = sqlite3.connect(target, timeout=LOCK_TIMEOUT_S)
    except sqlite3.Error:
        return None
    try:
        try:
            con.execute("begin immediate")
            rows = con.execute("select * from steps order by idx").fetchall()
            con.execute("rollback")
        except sqlite3.Error:
            return None
        return len(rows), fingerprint(rows)
    finally:
        con.close()


def acquire_lock(state_path, wait_s=30.0):
    """Serialise mirror runs: two of them reading and saving the same record
    would otherwise overwrite each other's entries."""
    path = os.path.abspath(state_path) + ".lock"
    os.makedirs(os.path.dirname(path), exist_ok=True)
    fd = open(path, "a")
    deadline = time.monotonic() + wait_s
    while True:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return fd
        except OSError:
            if time.monotonic() >= deadline:
                fd.close()
                raise RuntimeError("another mirror run is still going on")
            time.sleep(0.1)


def load_state(path):
    try:
        with open(path) as f:
            state = json.load(f)
    except (OSError, ValueError):
        state = {}
    if not isinstance(state, dict) or not isinstance(state.get("files"), dict):
        return {"files": {}}
    return state


def save_state(path, state):
    path = os.path.abspath(path)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".cli-mirror-state-", dir=os.path.dirname(path))
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(state, f, indent=1, sort_keys=True)
            f.write("\n")
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
    except BaseException:
        remove(tmp)
        raise


def mirror(source, dest, state, skip=(), dry_run=False, now=None):
    """Bring the copies under dest in line with the CLI files under source."""
    now = time.time() if now is None else now
    files = state["files"]
    report = {"source": source, "dest": dest, "new": [], "updated": [], "removed": [], "unchanged": 0,
              "conflicts": [], "conflicts_ongoing": 0, "busy": list(skip), "errors": {}, "reopened": 0}
    if not os.path.isdir(source):
        report["error"] = "source directory does not exist: %s" % source
        return report
    if not dry_run:
        os.makedirs(dest, exist_ok=True)

    present = sorted(name for name in os.listdir(source)
                     if name.endswith(".db") and is_sqlite(os.path.join(source, name)))
    for name in present:
        cid = name[:-3]
        src = os.path.join(source, name)
        target = os.path.join(dest, name)
        entry = files.get(cid)
        has_copy = is_regular_file(target) and is_sqlite(target)
        try:
            skey = source_key(src)
            if entry and has_copy:
                if entry.get("conflict"):
                    # Settled once and for all: this copy stays as it is.
                    entry["source"] = skey
                    report["conflicts_ongoing"] += 1
                    continue
                if entry.get("source") == skey:
                    # The CLI file is exactly what was installed; at most the
                    # WebUI rewrote pages of its own copy (a checkpoint does).
                    entry["copy"] = stat_key(target)
                    report["unchanged"] += 1
                    continue
            if cid in skip:
                continue

            fd, tmp = tempfile.mkstemp(prefix=".%s." % cid, suffix=".tmp", dir=None if dry_run else dest)
            os.close(fd)
            try:
                snapshot(src, tmp)
                digest, (steps, mark) = sha256_of(tmp), profile_snapshot(tmp)
                opened = False
                if has_copy:
                    if sha256_of(target) == digest:
                        # Already up to date; only the CLI's housekeeping changed.
                        files[cid] = dict(entry or {}, sha256=digest, steps=steps, source=skey,
                                          copy=stat_key(target), installed=(entry or {}).get("installed", now))
                        report["unchanged"] += 1
                        continue
                    # The WebUI keeps -wal/-shm next to a conversation it has
                    # loaded; it only re-reads the file after a restart.
                    opened = bool(sidecars(target))
                    current = profile_copy(target)
                    if current is None:
                        report["busy"].append(cid)
                        continue
                    if entry:
                        # There is a record of the installed copy: more steps in
                        # the copy than were installed means a turn was sent
                        # from the WebUI.
                        diverged = current[0] > entry["steps"]
                    else:
                        # Without a record the copy's own steps tell: one that
                        # merely lags behind has the snapshot's first steps.
                        diverged = current[0] > steps or (current[0] == steps and current[1] != mark)
                    if diverged:
                        # Keep those turns.  From now on this copy no longer
                        # follows the CLI.
                        files[cid] = dict(entry or {}, steps=steps, source=skey, conflict=now,
                                          installed=(entry or {}).get("installed", now))
                        report["conflicts"].append(cid)
                        continue
                elif os.path.lexists(target):
                    # A symlink or a non-database file of that name is not ours to replace.
                    report["busy"].append(cid)
                    continue
                if not dry_run:
                    # The sidecar files belong to the copy being replaced.
                    for extra in sidecars(target):
                        remove(extra)
                    os.replace(tmp, target)
                files[cid] = {"sha256": digest, "steps": steps, "source": skey, "copy": stat_key(target), "installed": now}
                if opened:
                    # The WebUI had the old version loaded; it only re-reads
                    # the file after a restart.
                    report["reopened"] += 1
                (report["updated"] if has_copy else report["new"]).append(cid)
            finally:
                remove(tmp)
        except (OSError, sqlite3.Error) as e:
            report["errors"][cid] = "%s: %s" % (type(e).__name__, e)

    # Conversations deleted in the CLI disappear from the mirror as well,
    # unless the WebUI added turns to them.
    for cid in sorted(set(files) - {name[:-3] for name in present}):
        entry = files[cid]
        target = os.path.join(dest, cid + ".db")
        if entry.get("conflict") or "steps" not in entry or not is_regular_file(target):
            continue
        try:
            current = profile_copy(target)
        except (OSError, sqlite3.Error) as e:
            report["errors"][cid] = "%s: %s" % (type(e).__name__, e)
            continue
        if current is None:
            report["busy"].append(cid)
            continue
        if current[0] > entry["steps"]:
            entry["conflict"] = now
            continue
        if not dry_run:
            for extra in sidecars(target):
                remove(extra)
            remove(target)
        del files[cid]
        report["removed"].append(cid)

    return report


def main():
    parser = argparse.ArgumentParser(description="Mirror Antigravity CLI conversations into the WebUI's data directory.")
    parser.add_argument("--source", default=DEFAULT_SOURCE,
                        help="conversation directory of the CLI (read only; default: %s)" % DEFAULT_SOURCE)
    parser.add_argument("--dest", default=DEFAULT_DEST,
                        help="conversation directory of the WebUI (default: %s)" % DEFAULT_DEST)
    parser.add_argument("--state", default=DEFAULT_STATE,
                        help="file recording which copies were installed (default: %(default)s)")
    parser.add_argument("--skip", nargs="*", default=[], metavar="ID",
                        help="conversation IDs to leave alone this run (e.g. a turn is running in the WebUI)")
    parser.add_argument("--dry-run", action="store_true", help="report what would change without installing anything")
    parser.add_argument("--json", action="store_true", help="print the report as JSON instead of prose")
    args = parser.parse_args()

    source, dest, state_path = (os.path.expanduser(p) for p in (args.source, args.dest, args.state))
    try:
        lock = None if args.dry_run else acquire_lock(state_path)
        state = load_state(state_path)
        report = mirror(source, dest, state, skip=args.skip, dry_run=args.dry_run)
        if "error" not in report and not args.dry_run:
            save_state(state_path, state)
        if lock is not None:
            lock.close()
    except (OSError, RuntimeError, sqlite3.Error) as e:
        print("cli mirror failed: %s" % e, file=sys.stderr)
        return 2
    if "error" in report:
        print("cli mirror failed: %s" % report["error"], file=sys.stderr)
        return 2

    for cid, message in sorted(report["errors"].items()):
        print("cli mirror: %s skipped: %s" % (cid, message), file=sys.stderr)
    if args.json:
        print(json.dumps(report))
        return 0

    print("cli mirror: %d new, %d updated, %d unchanged" % (
        len(report["new"]), len(report["updated"]), report["unchanged"]))
    verb = "would be" if args.dry_run else "is"
    for cid in report["removed"]:
        print("cli mirror: %s was deleted in the CLI, its copy %s removed" % (cid, verb))
    if report["reopened"]:
        print("cli mirror: %d updated cop%s the WebUI had already loaded; the new content shows after its next restart"
              % (report["reopened"], "y is" if report["reopened"] == 1 else "ies are"))
    for cid in report["busy"]:
        print("cli mirror: %s left alone (in use)" % cid)
    for cid in report["conflicts"]:
        print("cli mirror: %s was continued in the WebUI; that copy is kept and no longer follows the CLI" % cid)
    if report["conflicts_ongoing"]:
        print("cli mirror: %d conflicted cop%s not following the CLI" % (
            report["conflicts_ongoing"], "y is" if report["conflicts_ongoing"] == 1 else "ies are"))
    return 0


if __name__ == "__main__":
    sys.exit(main())
