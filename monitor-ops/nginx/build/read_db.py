import sqlite3

db = sqlite3.connect(r'/mnt/d/workspace/deb/env/nginx/ep-nginx-linux/nginx-ui/database.db')
cur = db.cursor()
cur.execute("SELECT name FROM sqlite_master WHERE type='table'")
tables = [r[0] for r in cur.fetchall()]
print('TABLES:', tables)
for t in tables:
    if 'user' in t.lower() or 'auth' in t.lower():
        cur.execute("PRAGMA table_info(%s)" % t)
        cols = [c[1] for c in cur.fetchall()]
        print('---', t, 'cols:', cols)
        cur.execute("SELECT * FROM %s" % t)
        for row in cur.fetchall():
            print('   ', row)
