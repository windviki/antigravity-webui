#!/usr/bin/env python3
"""Tests for mirror-cli-conversations.py.  Run by `go test` (TestMirrorScript)
or directly:  python3 scripts/test_mirror_cli_conversations.py"""
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import unittest

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "mirror-cli-conversations.py")
IDA, IDB, IDC = ("aaaaaaaa-0000-0000-0000-00000000000%d" % i for i in range(3))


def db_path(directory, cid):
    return os.path.join(directory, cid + ".db")


def connect(path):
    con = sqlite3.connect(path)
    con.execute("pragma journal_mode=wal")
    return con


def create(directory, cid, steps):
    """A conversation file as the CLI leaves it: WAL mode, a steps table."""
    path = db_path(directory, cid)
    con = connect(path)
    con.execute("create table steps(idx integer primary key, step_type text, status text, step_payload blob)")
    con.executemany("insert into steps values (?, 'user_input', 'DONE', ?)",
                    [(i, ("step %d of %s" % (i, cid[-1])).encode()) for i in range(steps)])
    con.commit()
    con.execute("pragma wal_checkpoint(truncate)")
    con.close()
    os.chmod(path, 0o600)
    return path


def append_step(path, payload, keep_open=False):
    """The way a session appends a turn; the write may still sit in the WAL.

    With keep_open the connection stays open, as it does while a CLI session is
    running, so the WAL file remains next to the database.
    """
    con = connect(path)
    con.execute("insert into steps values ((select max(idx) + 1 from steps), 'assistant', 'DONE', ?)", (payload,))
    con.commit()
    if keep_open:
        return con
    con.execute("pragma wal_checkpoint(truncate)")
    con.close()
    return None


def rewrite(path):
    """Different bytes and mtime, the same steps (the CLI updated other data)."""
    con = connect(path)
    con.execute("update steps set step_type = 'user_input_rewritten' where idx = 0")
    con.commit()
    con.execute("pragma wal_checkpoint(truncate)")
    con.close()
    os.utime(path, (time.time() + 5, time.time() + 5))


def steps_of(path):
    con = sqlite3.connect("file:%s?mode=ro&immutable=1" % path.replace("?", "%3f"), uri=True)
    try:
        return con.execute("select count(*) from steps").fetchone()[0]
    finally:
        con.close()


def digest(path):
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()


def directory_state(directory):
    """Everything about a directory a mirror must never change.  (The access
    time is left out: any reader may update it.)"""
    result = {}
    for name in sorted(os.listdir(directory)):
        st = os.stat(os.path.join(directory, name))
        result[name] = (st.st_size, st.st_mtime_ns, st.st_ctime_ns, digest(os.path.join(directory, name)))
    return result


class MirrorTest(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="mirror-test-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.src = os.path.join(self.root, "src")
        self.dest = os.path.join(self.root, "dest")
        self.state = os.path.join(self.root, "runtime", "state.json")
        os.mkdir(self.src)

    def run_mirror(self, *args):
        cmd = [sys.executable, "-I", SCRIPT, "--source", self.src, "--dest", self.dest, "--state", self.state, "--json"]
        proc = subprocess.run(cmd + list(args), capture_output=True, text=True)
        try:
            report = json.loads(proc.stdout)
        except ValueError:
            report = None
        return proc.returncode, report, proc.stderr

    def assert_report(self, code, report):
        self.assertIsNotNone(report, "the mirror printed no report")
        self.assertEqual(code, 0)

    def assert_dest_steps(self, cid, steps):
        self.assertEqual(steps_of(db_path(self.dest, cid)), steps, "copy of %s" % cid)

    def test_dry_run_installs_nothing(self):
        create(self.src, IDA, 3)
        code, report, _ = self.run_mirror("--dry-run")
        self.assert_report(code, report)
        self.assertEqual(report["new"], [IDA])
        self.assertFalse(os.path.exists(self.dest))
        self.assertFalse(os.path.exists(self.state))
        self.assertFalse(os.path.exists(self.state + ".lock"))

    def test_new_copies_and_fast_path(self):
        for cid, steps in ((IDA, 3), (IDB, 10)):
            create(self.src, cid, steps)
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["new"], report["updated"], report["unchanged"]), ([IDA, IDB], [], 0))
        self.assert_dest_steps(IDA, 3)
        self.assert_dest_steps(IDB, 10)
        self.assertEqual(sorted(os.listdir(self.dest)), sorted([IDA + ".db", IDB + ".db"]))

        before = directory_state(self.src)
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["new"], report["updated"], report["unchanged"]), ([], [], 2))
        self.assertEqual(directory_state(self.src), before, "the CLI directory was touched")

    def test_cli_directory_is_left_without_a_trace(self):
        create(self.src, IDA, 3)
        before = directory_state(self.src)
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual(report["new"], [IDA])
        # Not even the -wal/-shm files SQLite would create when opening the file.
        self.assertEqual(directory_state(self.src), before)

    def test_copy_follows_the_cli_even_while_a_session_is_still_appending(self):
        create(self.src, IDA, 3)
        self.run_mirror()
        session = append_step(db_path(self.src, IDA), b"from the CLI", keep_open=True)  # not checkpointed yet
        try:
            self.assertTrue(os.path.exists(db_path(self.src, IDA) + "-shm"))
            untouched = digest(db_path(self.src, IDA))
            code, report, _ = self.run_mirror()
            self.assert_report(code, report)
            self.assertEqual(report["updated"], [IDA])
            self.assertEqual(digest(db_path(self.src, IDA)), untouched, "the CLI's file was checkpointed or rewritten")
        finally:
            session.close()
        self.assert_dest_steps(IDA, 4)  # consistent snapshot including the WAL
        self.assertEqual(os.listdir(self.dest), [IDA + ".db"])

    def test_copy_includes_a_wal_left_behind_by_an_interrupted_session(self):
        # After a crash the WAL still holds its frames, but the -shm is gone and
        # no process has the file open.
        create(self.src, IDA, 3)
        path = db_path(self.src, IDA)
        session = append_step(path, b"never checkpointed", keep_open=True)
        keep = db_path(self.root, IDA)
        shutil.copyfile(path, keep)
        shutil.copyfile(path + "-wal", keep + "-wal")
        session.close()  # a clean exit checkpoints and removes the WAL ...
        shutil.copyfile(keep, path)  # ... so put the interrupted state back
        shutil.copyfile(keep + "-wal", path + "-wal")
        self.assertFalse(os.path.exists(path + "-shm"))
        self.assertEqual(steps_of(path), 3)
        before = directory_state(self.src)

        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assert_dest_steps(IDA, 4)  # the frames in the WAL are part of the conversation
        self.assertEqual(directory_state(self.src), before)

    def test_cli_rewrite_with_the_same_steps_replaces_the_copy(self):
        create(self.src, IDA, 3)
        self.run_mirror()
        before = digest(db_path(self.dest, IDA))
        rewrite(db_path(self.src, IDA))
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual(report["updated"], [IDA])
        self.assertNotEqual(digest(db_path(self.dest, IDA)), before)
        self.assert_dest_steps(IDA, 3)

    def test_housekeeping_change_in_the_cli_file_is_not_a_copy(self):
        create(self.src, IDA, 3)
        self.run_mirror()
        before = os.stat(db_path(self.dest, IDA)).st_mtime_ns
        os.utime(db_path(self.src, IDA), (time.time() + 5, time.time() + 5))  # e.g. restored from a backup
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["updated"], report["unchanged"]), ([], 1))
        self.assertEqual(os.stat(db_path(self.dest, IDA)).st_mtime_ns, before)

    def test_copy_continued_in_the_webui_is_kept(self):
        create(self.src, IDA, 3)
        self.run_mirror()
        append_step(db_path(self.dest, IDA), b"a turn sent from the browser")
        self.assert_dest_steps(IDA, 4)

        rewrite(db_path(self.src, IDA))  # the CLI file changes later
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["conflicts"], report["updated"]), ([IDA], []))
        self.assert_dest_steps(IDA, 4)

        append_step(db_path(self.src, IDA), b"a turn typed in the terminal")
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["conflicts"], report["conflicts_ongoing"], report["updated"]), ([], 1, []))
        self.assert_dest_steps(IDA, 4)

    def test_conflict_is_recognised_without_a_state_file(self):
        create(self.src, IDA, 3)
        self.run_mirror()
        append_step(db_path(self.dest, IDA), b"from the browser")  # continued in the WebUI
        append_step(db_path(self.src, IDA), b"from the terminal")  # and later in the CLI as well
        os.remove(self.state)
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual(report["conflicts"], [IDA])
        self.assert_dest_steps(IDA, 4)

    def test_copy_in_use_is_left_for_the_next_run(self):
        create(self.src, IDA, 3)
        self.run_mirror()
        rewrite(db_path(self.src, IDA))
        holder = connect(db_path(self.dest, IDA))
        holder.execute("begin immediate")
        try:
            code, report, _ = self.run_mirror()
            self.assert_report(code, report)
            self.assertEqual((report["busy"], report["updated"]), ([IDA], []))
        finally:
            holder.rollback()
            holder.close()
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual(report["updated"], [IDA])

    def test_skipped_conversations_are_not_touched(self):
        for cid in (IDA, IDB):
            create(self.src, cid, 2)
        _, report, _ = self.run_mirror("--skip", IDA)
        self.assertEqual((report["new"], report["busy"]), ([IDB], [IDA]))
        self.assertFalse(os.path.exists(db_path(self.dest, IDA)))

    def test_replaced_copy_drops_the_sidecar_files_of_the_old_one_and_says_so(self):
        create(self.src, IDA, 3)
        self.run_mirror()
        for ext in ("-wal", "-shm"):  # kept by the WebUI while it has the copy loaded
            open(db_path(self.dest, IDA) + ext, "wb").close()
        rewrite(db_path(self.src, IDA))
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["updated"], report["reopened"]), ([IDA], 1))
        self.assertEqual(os.listdir(self.dest), [IDA + ".db"])

    def test_foreign_file_of_the_same_name_is_not_replaced(self):
        create(self.src, IDA, 3)
        os.mkdir(self.dest)
        other = os.path.join(self.dest, IDA + ".db")
        with open(other, "wb") as f:
            f.write(b"not a database")
        _, report, _ = self.run_mirror()
        self.assertEqual((report["new"], report["busy"], report["errors"]), ([], [IDA], {}))
        with open(other, "rb") as f:
            self.assertEqual(f.read(), b"not a database")

    def test_conversation_deleted_in_the_cli_disappears_from_the_mirror(self):
        for cid in (IDA, IDB, IDC):
            create(self.src, cid, 2)
        self.run_mirror()
        append_step(db_path(self.dest, IDB), b"from the browser")  # this one lives on in the WebUI
        os.remove(db_path(self.src, IDA))
        os.remove(db_path(self.src, IDB))
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["removed"], report["errors"]), ([IDA], {}))
        self.assertFalse(os.path.exists(db_path(self.dest, IDA)))
        self.assert_dest_steps(IDB, 3)
        self.assert_dest_steps(IDC, 2)
        code, report, _ = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual((report["removed"], report["unchanged"]), ([], 1))

    def test_unreadable_source_file_is_reported_and_the_rest_is_mirrored(self):
        create(self.src, IDA, 2)
        create(self.src, IDB, 2)
        with open(db_path(self.src, IDC), "wb") as f:
            f.write(b"SQLite format 3\x00truncated")
        code, report, err = self.run_mirror()
        self.assert_report(code, report)
        self.assertEqual(sorted(report["new"]), [IDA, IDB])
        self.assertIn(IDC, report["errors"])
        self.assertIn(IDC, err)
        self.assertFalse(os.path.exists(db_path(self.dest, IDC)))

    def test_missing_source_directory(self):
        os.rmdir(self.src)
        code, report, err = self.run_mirror()
        self.assertEqual((code, report), (2, None))
        self.assertIn("source directory", err)

    def test_prose_report(self):
        create(self.src, IDA, 2)
        proc = subprocess.run([sys.executable, "-I", SCRIPT, "--source", self.src, "--dest", self.dest,
                               "--state", self.state], capture_output=True, text=True)
        self.assertEqual(proc.returncode, 0)
        self.assertIn("1 new", proc.stdout)

    def test_concurrent_runs_do_not_corrupt_the_state(self):
        create(self.src, IDA, 2)
        codes = []
        lock = threading.Lock()

        def run():
            code = self.run_mirror()[0]
            with lock:
                codes.append(code)

        threads = [threading.Thread(target=run) for _ in range(3)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        self.assertEqual(codes, [0, 0, 0])
        self.assertEqual(os.listdir(self.dest), [IDA + ".db"])
        self.assert_dest_steps(IDA, 2)
        with open(self.state) as f:
            self.assertIn(IDA, json.load(f)["files"])


if __name__ == "__main__":
    unittest.main()
