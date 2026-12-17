# Renders the real rex-dispatch dashboard, fed sample data, to HTML pages.
import json, os, pty, select, socket, socketserver, struct, fcntl, termios, threading, time, sys, html
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler
import pyte

BIN, OUT = sys.argv[1], sys.argv[2]
COLS, ROWS = 104, int(os.environ.get('ROWS', '34'))
now = datetime.now(timezone.utc)
iso = lambda d: (now - d).isoformat().replace('+00:00', 'Z')

def be(name, label, title, program, machine='running', age=timedelta(minutes=20), archived=False, summary=None):
    b = {'name': name, 'spare': False, 'ready': True, 'connected': machine == 'running', 'machine': machine,
         'program': program, 'created_at': iso(age), 'sessions': [{'session_id': 'session:' + name, 'label': label}]}
    if archived:
        b['archived'] = True; b['archived_at'] = iso(timedelta(days=1)); b['connected'] = False
    if summary is not None:
        summary.setdefault('title', title); summary['updated_at'] = iso(timedelta(minutes=2)); b['summary'] = summary
    return b

backends = [
    {'name': 'rex-dispatch-template', 'template': True, 'ready': True, 'machine': 'paused', 'created_at': iso(timedelta(days=3)), 'sessions': []},
    be('rexd-k2v9qa', 'flaky-auth', 'Fix the flaky login test', 'working', age=timedelta(minutes=12), summary={
        'first_prompt': 'The login test in auth_test.go fails about one run in five on CI. Find out why and fix it.',
        'last_prompt': 'Run it 200 times to be sure.',
        'last_reply': "Found it: the test shares a session cache with the logout test, and they race when run in parallel. I gave each test its own cache and I'm running it 200 times now; 140 passes so far, no failures.",
        'cost_usd': 1.84, 'lines_added': 23, 'lines_removed': 9}),
    be('rexd-p7m3xe', 'dark-mode', 'Add dark mode to settings', 'blocked', age=timedelta(minutes=41), summary={
        'first_prompt': 'Add a dark mode toggle to the settings page, and remember the choice.',
        'last_reply': 'The toggle works and the choice is saved per user. Should dark mode also follow the system setting when someone has never chosen?',
        'cost_usd': 2.37, 'lines_added': 186, 'lines_removed': 31}),
    be('rexd-w4c8rn', 'ci-actions', 'Move CI to GitHub Actions', 'done', age=timedelta(hours=2), summary={
        'first_prompt': 'Port our CircleCI config to GitHub Actions, with the same caching.',
        'last_reply': 'Done. The workflow runs in 6m10s, down from 9m. I opened a pull request with the change.',
        'cost_usd': 3.02, 'lines_added': 142, 'lines_removed': 0}),
    be('rexd-h1t6bz', 'pricing-page', 'Draft the new pricing page', 'idle', machine='paused', age=timedelta(hours=5), summary={
        'first_prompt': 'Draft a pricing page with three plans, using the copy in docs/pricing.md.',
        'last_reply': 'Here is the draft at /pricing, with the three plans side by side.',
        'cost_usd': 0.96, 'lines_added': 120, 'lines_removed': 4}),
    be('rexd-z8q2lu', 'query-planner', 'Why the reports query got slow', 'idle', machine='paused', age=timedelta(days=2), archived=True, summary={
        'first_prompt': 'The monthly reports query went from 2s to 40s last week. Figure out why.',
        'last_reply': 'A missing index after the orders migration. Adding it brings the query back to 1.8s.',
        'cost_usd': 1.12, 'lines_added': 6, 'lines_removed': 0}),
    {'name': 'rexd-f3n7yk', 'spare': True, 'ready': True, 'machine': 'running', 'created_at': iso(timedelta(minutes=3)), 'sessions': []},
]
STATUS = {
    'address': 'ssh://rex-dispatch.archil', 'ready': True,
    'template': {'name': 'rex-dispatch-template', 'status': 'paused'},
    'claude': {'logged_in': True, 'logged_in_at': iso(timedelta(days=3))},
    'backends': backends,
    'options': {'spares': 1, 'on_close': 'delete', 'keep_awake': True, 'archil': ['archil'], 'state_dir': '/root/.local/state/rex-dispatch'},
    'setup': {'archil': True, 'template': 'ready', 'log': [], 'error': ''},
}
SETUP = json.loads(json.dumps(STATUS))
SETUP.update(ready=False, backends=[], claude={'logged_in': False, 'logged_in_at': '0001-01-01T00:00:00Z'})
SETUP['template']['status'] = 'running'
import datetime as _dt
_now = _dt.datetime.now(_dt.timezone.utc)
def _ago(sec): return (_now - _dt.timedelta(seconds=sec)).isoformat()
SETUP['setup'] = {'archil': True, 'template': 'building', 'error': '',
    'steps': [
        {'label': 'Creating the sandbox rex-dispatch-template', 'started': _ago(31), 'took': 23_400_000_000},
        {'label': 'Starting Rex', 'started': _ago(8)},
    ],
    'log': ['Created service rex.']}
current = {'st': STATUS}

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        raw = json.dumps(current['st']).encode()
        self.send_response(200); self.send_header('Content-Type', 'application/json'); self.send_header('Content-Length', str(len(raw))); self.end_headers(); self.wfile.write(raw)
    def do_POST(self):
        self.send_response(200); self.send_header('Content-Length', '2'); self.end_headers(); self.wfile.write(b'{}')
    def log_message(self, *a): pass
class S(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    def get_request(self):
        r, _ = super().get_request(); return r, ('local', 0)
sock = os.path.join(OUT, 'status.sock')
if os.path.exists(sock): os.remove(sock)
srv = S(sock, H); threading.Thread(target=srv.serve_forever, daemon=True).start()

pid, fd = pty.fork()
if pid == 0:
    os.environ['TERM'] = 'xterm-256color'
    os.execv(BIN, [BIN, 'status', '-watch', '-socket', sock])
fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack('HHHH', ROWS, COLS, 0, 0))
screen = pyte.Screen(COLS, ROWS); stream = pyte.ByteStream(screen)
def pump(t):
    end = time.time() + t
    while time.time() < end:
        r, _, _ = select.select([fd], [], [], 0.05)
        if r:
            try: data = os.read(fd, 65536)
            except OSError: return
            stream.feed(data.replace(b'\x1b[2m', b'\x1b[90m'))  # pyte has no dim; draw it grey
def key(k, t=1.0):
    os.write(fd, k); pump(t)

PAL = {'black': '#45475a', 'red': '#f38ba8', 'green': '#a6e3a1', 'brown': '#f9e2af', 'yellow': '#f9e2af', 'blue': '#89b4fa',
       'magenta': '#f5c2e7', 'cyan': '#89dceb', 'white': '#bac2de', 'brightblack': '#7f849c', 'default': '#cdd6f4'}
BG = '#1e1e2e'
def save(name, title):
    rows = []
    for y in range(ROWS):
        line = screen.buffer[y]; out = []; x = 0
        while x < COLS:
            c = line[x]; ch = c.data or ' '
            fg = PAL.get(c.fg, '#' + c.fg if len(c.fg) == 6 else PAL['default']); bg = PAL.get(c.bg, BG) if c.bg != 'default' else BG
            if c.reverse: fg, bg = (BG if bg == BG else bg), (fg if fg != PAL['default'] else '#cdd6f4')
            style = f'color:{fg};background:{bg};' + ('font-weight:700;' if c.bold else '')
            out.append(f'<span style="{style}">{html.escape(ch)}</span>'); x += 1
        rows.append(''.join(out))
    page = f'''<!DOCTYPE html><html><head><meta charset="utf-8"><style>
body{{margin:0;background:#11111b;display:flex;justify-content:center;align-items:center;min-height:100vh}}
.win{{background:{BG};border-radius:12px;box-shadow:0 20px 60px rgba(0,0,0,.5);overflow:hidden;border:1px solid #313244}}
.bar{{height:34px;display:flex;align-items:center;padding:0 14px;gap:8px;background:#181825;color:#a6adc8;font:13px -apple-system,sans-serif}}
.d{{width:12px;height:12px;border-radius:50%}} .t{{flex:1;text-align:center;margin-right:52px}}
pre{{margin:0;padding:14px 18px 18px;font:14px/1.32 "SF Mono",Menlo,monospace;color:#cdd6f4}}
</style></head><body><div class="win"><div class="bar"><span class="d" style="background:#ff5f57"></span><span class="d" style="background:#febc2e"></span><span class="d" style="background:#28c840"></span><span class="t">{html.escape(title)}</span></div><pre>{chr(10).join(rows)}</pre></div></body></html>'''
    open(os.path.join(OUT, name + '.html'), 'w').write(page)

pump(3)
if os.environ.get('SETUP'):
    current['st'] = SETUP; pump(3.5); save('setup', 'rex-dispatch — Setup'); os.kill(pid, 9); srv.shutdown(); print('ok'); sys.exit(0)
key(b'\x1b[B', 1.5)   # select the second row
save('sandboxes', 'rex-dispatch — Sandboxes')
key(b'/', 0.5); [key(bytes([c]), 0.15) for c in b'auth']; pump(1.5)
save('search', 'rex-dispatch — Sandboxes')
key(b'\x1b', 0.8); key(b'\x1b', 0.8)
key(b'2', 1.5)
save('settings', 'rex-dispatch — Settings')
if os.environ.get('SETUP'):
    current['st'] = SETUP; key(b'1', 3.5)
    save('setup', 'rex-dispatch — Setup')
os.kill(pid, 9); srv.shutdown()
print('ok')
