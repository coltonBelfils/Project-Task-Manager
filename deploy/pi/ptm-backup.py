#!/usr/bin/env python3
"""Back up ptm's databases, check each copy, and tell how old the last good backup is.

  ptm-backup.py            back up now (ptm-backup.timer does this daily)
  ptm-backup.py --status   age of the last good backup of each database

Only a copy that passed its check gets a backup's name, so the newest one is the last good one.
Both exit 1 when a database has no recent good backup.
"""
import argparse, datetime, gzip, os, re, shutil, sqlite3, sys, tempfile

DATABASES = ("ptm", "ptm-feedback")
KEEP = datetime.timedelta(days=14)
TOO_OLD = datetime.timedelta(hours=36)  # the timer runs daily
STAMP = "%Y%m%d-%H%M%S"


def good_backups(backup_dir, name):
    """The database's backups as (time, path), oldest first."""
    found = []
    if os.path.isdir(backup_dir):
        for fn in os.listdir(backup_dir):
            m = re.fullmatch(re.escape(name) + r"-(\d{8}-\d{6})\.db\.gz", fn)
            if m:
                found.append((datetime.datetime.strptime(m[1], STAMP), os.path.join(backup_dir, fn)))
    return sorted(found)


def check(path):
    """Raise unless SQLite finds the database at path sound."""
    con = sqlite3.connect(path)
    try:
        problems = [row[0] for row in con.execute("PRAGMA integrity_check(5)")]
    finally:
        con.close()
    if problems != ["ok"]:
        raise ValueError("integrity check: " + "; ".join(problems))


def back_up(src_path, backup_dir, name, now):
    """Copy the live database, check the copy, compress it, and only then give it its name."""
    with tempfile.TemporaryDirectory(prefix=".new-", dir=backup_dir) as tmp:
        copy, packed = os.path.join(tmp, "copy.db"), os.path.join(tmp, "copy.db.gz")
        src = sqlite3.connect(src_path, timeout=10.0)
        try:
            dst = sqlite3.connect(copy)
            try:
                src.backup(dst)
            finally:
                dst.close()
        finally:
            src.close()
        check(copy)
        with open(copy, "rb") as f_in, gzip.open(packed, "wb", compresslevel=6) as f_out:
            shutil.copyfileobj(f_in, f_out)
        with gzip.open(packed, "rb") as f:  # reading to the end checks length and checksum
            while f.read(1 << 20):
                pass
        os.chmod(packed, 0o600)
        with open(packed, "rb") as f:
            os.fsync(f.fileno())
        out = os.path.join(backup_dir, f"{name}-{now.strftime(STAMP)}.db.gz")
        os.replace(packed, out)
    return out


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--data-dir", default=os.path.expanduser("~/.local/share/ptm"), help="folder with the databases")
    ap.add_argument("--status", action="store_true", help="only tell how old the last good backups are")
    args = ap.parse_args()
    backup_dir = os.path.join(args.data_dir, "backups")
    now = datetime.datetime.now()
    failed = False

    for name in DATABASES:
        src_path = os.path.join(args.data_dir, name + ".db")
        if not os.path.exists(src_path):
            if name == "ptm":
                print(f"{name}.db: FAILED: there is no {src_path}", file=sys.stderr)
                failed = True
            continue
        if not args.status:
            os.makedirs(backup_dir, mode=0o700, exist_ok=True)
            try:
                print(f"{name}.db: backed up to {back_up(src_path, backup_dir, name, now)}")
            except (sqlite3.Error, ValueError, OSError, EOFError) as e:
                print(f"{name}.db: backup FAILED: {e}", file=sys.stderr)
                failed = True
            else:
                # Only now is there a newer good backup than the ones to delete.
                for made, path in good_backups(backup_dir, name)[:-1]:
                    if now - made > KEEP:
                        os.unlink(path)
        good = good_backups(backup_dir, name)
        if not good:
            print(f"{name}.db: no good backup in {backup_dir}")
            failed = True
            continue
        made, path = good[-1]
        age = max(now - made, datetime.timedelta())
        old = age > TOO_OLD
        failed |= old
        hours = age.seconds // 3600
        text = f"{age.days}d {hours}h" if age.days else f"{hours}h"
        print(f"{name}.db: last good backup {text} ago{' (TOO OLD)' if old else ''}: {path}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
