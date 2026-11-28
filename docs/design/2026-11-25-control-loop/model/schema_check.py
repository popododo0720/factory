import sqlite3, re, sys
src = open(sys.argv[1]).read()
tables = re.findall(r"CREATE TABLE IF NOT EXISTS (?:agents|pod_runs|sessions|turns) \(.*?\) STRICT;", src, re.S)
turns = [t for t in tables if "EXISTS turns" in t][0]
new = turns.replace("\tcreated_at  INTEGER NOT NULL,", "\tabort_at    INTEGER, -- Running only: an abort was asked for\n\tcreated_at  INTEGER NOT NULL,")
new = new.replace("WHEN 'queued' THEN wait_reason IS NOT NULL", "WHEN 'queued' THEN abort_at IS NULL AND wait_reason IS NOT NULL")
new = new.replace("ELSE outcome IS NOT NULL AND outcome IN", "ELSE abort_at IS NULL AND outcome IS NOT NULL AND outcome IN")
assert new != turns and new.count("abort_at") == 3
db = sqlite3.connect(":memory:", isolation_level=None)
db.execute("PRAGMA foreign_keys = 1")
for t in tables:
    db.execute(new if t is turns else t)
db.executescript("""
CREATE UNIQUE INDEX turns_running ON turns (agent) WHERE state = 'running';
CREATE TRIGGER turns_done_final BEFORE UPDATE ON turns WHEN OLD.state = 'done'
  BEGIN SELECT RAISE(ABORT, 'a done turn does not change'); END;
CREATE TRIGGER turns_no_delete BEFORE DELETE ON turns
  BEGIN SELECT RAISE(ABORT, 'turns are never deleted'); END;
""")
cols = [r[1] for r in db.execute("PRAGMA table_info(agents)")]
print("sqlite", sqlite3.sqlite_version, "agents cols", cols)
def ok(sql, *a):
    db.execute(sql, a)
def refused(what, sql, *a):
    try:
        db.execute(sql, a)
    except sqlite3.Error as e:
        print("refused:", what, "->", e); return
    print("NOT REFUSED:", what); sys.exit(1)
# minimal agent + session rows: read required columns
def insert_min(table, **vals):
    info = list(db.execute(f"PRAGMA table_info({table})"))
    row = {}
    for cid, name, typ, notnull, dflt, pk in info:
        if name in vals: row[name] = vals[name]
        elif notnull or pk: row[name] = 0 if typ == "INTEGER" else (b"" if typ == "BLOB" else "")
    db.execute(f"INSERT INTO {table} ({','.join(row)}) VALUES ({','.join('?'*len(row))})", list(row.values()))
try:
    insert_min("agents", id="a1", harness="pi", lifetime="standing", pod_mode="on_demand", secret_refs="[]", spawn_disposable="no", spawn_standing="no")
except sqlite3.Error as e:
    print("agent insert needs more:", e); 
    print([t for t in tables if "EXISTS agents" in t][0]); sys.exit(2)
insert_min("sessions", id="s1", agent="a1")
q = "INSERT INTO turns (id, session, agent, from_kind, from_id, send_key, input, state, wait_reason, created_at) VALUES (?, 's1', 'a1', 'system', '', '', 'hi', 'queued', '', 1)"
ok(q, "t1"); ok(q, "t2")
run = "UPDATE turns SET state = 'running', wait_reason = NULL, started_at = 5 WHERE id = ? AND state = 'queued'"
ok(run, "t1")
refused("second running turn of the agent", run, "t2")
refused("abort mark on a queued turn", "UPDATE turns SET abort_at = 7 WHERE id = 't2'")
ok("UPDATE turns SET abort_at = 7 WHERE id = 't1' AND state = 'running' AND abort_at IS NULL")
print("abort asked twice changes", db.execute("UPDATE turns SET abort_at = 9 WHERE id = 't1' AND state = 'running' AND abort_at IS NULL").rowcount, "rows")
done = "UPDATE turns SET state = 'done', started_at = NULL, abort_at = NULL, outcome = 'aborted', final_text = '', error = '', ended_at = 8 WHERE id = ?"
refused("done turn keeping its abort mark", done.replace("abort_at = NULL, ", ""), "t1")
ok(done, "t1")
refused("change after done", "UPDATE turns SET outcome = 'completed' WHERE id = 't1'")
refused("delete", "DELETE FROM turns WHERE id = 't2'")
ok(run, "t2")
print("dispatch twice changes", db.execute(run, ("t2",)).rowcount, "rows")
print("all checks passed")
