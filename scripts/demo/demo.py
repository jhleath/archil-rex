# Records docs/images/demo.gif: the real rex-dispatch dashboard, fed sample
# data by a fake status server that acts on the dashboard's requests, drawn
# frame by frame with pyte and PIL. Run scripts/demo/make.sh.
import copy, fcntl, json, os, pty, re, select, socket, socketserver, struct, sys, termios, threading, time
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler
import pyte
from PIL import Image, ImageDraw, ImageFont

BIN, OUT = sys.argv[1], sys.argv[2]
COLS, ROWS = 100, 26
now = datetime.now(timezone.utc)
iso = lambda d: (now - d).isoformat().replace('+00:00', 'Z')

def be(name, label, title, program, machine='running', age=timedelta(minutes=20), archived=False, s=None):
    b = {'name': name, 'spare': False, 'ready': True, 'connected': machine == 'running', 'machine': machine,
         'program': program, 'created_at': iso(age), 'sessions': [{'session_id': 'session:' + name, 'label': label}]}
    if archived:
        b.update(archived=True, archived_at=iso(timedelta(days=1)), connected=False, sessions=[], last_label=label)
    if s is not None:
        s.setdefault('title', title); s['updated_at'] = iso(timedelta(minutes=2)); b['summary'] = s
    return b

lock = threading.Lock()
backends = [
    {'name': 'rex-dispatch-template', 'template': True, 'ready': True, 'machine': 'paused', 'created_at': iso(timedelta(days=3)), 'sessions': []},
    be('rexd-brave-otter-k2', 'flaky-auth', 'Fix the flaky login test', 'working', age=timedelta(minutes=12), s={
        'first_prompt': 'The login test fails about one run in five on CI. Find out why and fix it.',
        'last_reply': "Found it: the test shares a session cache with the logout test, and they race. Running it 200 times now.",
        'cost_usd': 1.84, 'lines_added': 23, 'lines_removed': 9}),
    be('rexd-calm-heron-p7', 'dark-mode', 'Add dark mode to settings', 'blocked', age=timedelta(minutes=41), s={
        'first_prompt': 'Add a dark mode toggle to the settings page, and remember the choice.',
        'last_reply': 'The toggle works and is saved per user. Should it also follow the system setting?',
        'cost_usd': 2.37, 'lines_added': 186, 'lines_removed': 31}),
    be('rexd-quiet-lynx-w4', 'ci-actions', 'Move CI to GitHub Actions', 'done', age=timedelta(hours=2), s={
        'first_prompt': 'Port our CircleCI config to GitHub Actions, with the same caching.',
        'last_reply': 'Done. The workflow runs in 6m10s, down from 9m. I opened a pull request.',
        'cost_usd': 3.02, 'lines_added': 142, 'lines_removed': 0}),
    be('rexd-sunny-wren-z8', 'query-planner', 'Why the reports query got slow', 'idle', machine='paused',
       age=timedelta(days=2), archived=True, s={
        'first_prompt': 'The monthly reports query went from 2s to 40s last week. Figure out why.',
        'last_reply': 'A missing index after the orders migration. Adding it brings it back to 1.8s.',
        'cost_usd': 1.12, 'lines_added': 6, 'lines_removed': 0}),
    {'name': 'rexd-spare-f3', 'spare': True, 'ready': True, 'machine': 'running', 'created_at': iso(timedelta(minutes=3)), 'sessions': []},
]
STATUS = {'address': 'ssh://rex-dispatch.archil', 'ready': True,
          'template': {'name': 'rex-dispatch-template', 'status': 'paused'},
          'claude': {'logged_in': True, 'logged_in_at': iso(timedelta(days=3))},
          'backends': backends,
          'options': {'spares': 1, 'on_close': 'archive', 'keep_awake': True, 'archil': [], 'state_dir': '/root'},
          'setup': {'archil': True, 'template': 'ready', 'log': [], 'error': ''}}

def find(name):
    return next(b for b in backends if b['name'] == name)

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        with lock:
            raw = json.dumps(STATUS).encode()
        self.send_response(200); self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(raw))); self.end_headers(); self.wfile.write(raw)
    def do_POST(self):
        m = re.match(r'/api/backends/([^/]+)/(\w+)', self.path)
        if m:
            name, action = m.groups()
            time.sleep(1.4)  # long enough to see the dashboard say what it's doing
            with lock:
                b = find(name)
                if action == 'fork':
                    f = copy.deepcopy(b); f['name'] = 'rexd-lucky-seal-kp'; f['created_at'] = iso(timedelta(0))
                    f['sessions'] = [{'session_id': 'session:fork', 'label': b['sessions'][0]['label'] + '-fork'}]
                    f['program'] = 'working'
                    backends.insert(1, f)
                elif action == 'restore':
                    b.update(archived=False, connected=True, machine='running', program='working', created_at=iso(timedelta(0)),
                             sessions=[{'session_id': 'session:' + name, 'label': b.get('last_label', name)}])
                    b.pop('archived_at', None)
        self.send_response(200); self.send_header('Content-Length', '2'); self.end_headers(); self.wfile.write(b'{}')
    def log_message(self, *a): pass

class S(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    def get_request(self):
        r, _ = super().get_request(); return r, ('local', 0)

sock = os.path.join(OUT, 'demo.sock')
if os.path.exists(sock): os.remove(sock)
srv = S(sock, H); threading.Thread(target=srv.serve_forever, daemon=True).start()

pid, fd = pty.fork()
if pid == 0:
    os.environ['TERM'] = 'xterm-256color'
    os.execv(BIN, [BIN, 'status', '-watch', '-socket', sock])
fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack('HHHH', ROWS, COLS, 0, 0))
screen = pyte.Screen(COLS, ROWS); stream = pyte.ByteStream(screen)

# ── Drawing ──────────────────────────────────────────────────────────────
PAL = {'black': '#45475a', 'red': '#f38ba8', 'green': '#a6e3a1', 'brown': '#f9e2af', 'yellow': '#f9e2af',
       'blue': '#89b4fa', 'magenta': '#f5c2e7', 'cyan': '#89dceb', 'white': '#bac2de',
       'brightblack': '#7f849c', 'default': '#cdd6f4'}
BG, OUTER, BAR = '#1e1e2e', '#11111b', '#181825'
S2 = 2  # drawn at twice the size, then halved, for smooth text
FS = 13 * S2
mono = ImageFont.truetype('/System/Library/Fonts/Menlo.ttc', FS, index=0)
monob = ImageFont.truetype('/System/Library/Fonts/Menlo.ttc', FS, index=1)
ui = ImageFont.truetype('/System/Library/Fonts/SFNS.ttf', 15 * S2) if os.path.exists('/System/Library/Fonts/SFNS.ttf') else monob
CW = round(mono.getlength('M')); LH = round(FS * 1.36)
PAD, BARH, CAPH, MARGIN = 16 * S2, 30 * S2, 54 * S2, 18 * S2
W = MARGIN * 2 + PAD * 2 + CW * COLS
H_ = MARGIN * 2 + BARH + PAD * 2 + LH * ROWS + CAPH

def color(c, default):
    if c == 'default': return default
    return PAL.get(c, '#' + c if re.fullmatch(r'[0-9a-fA-F]{6}', c) else default)

def render(caption):
    im = Image.new('RGB', (W, H_), OUTER); d = ImageDraw.Draw(im)
    x0, y0 = MARGIN, MARGIN
    x1, y1 = W - MARGIN, MARGIN + BARH + PAD * 2 + LH * ROWS
    d.rounded_rectangle((x0, y0, x1, y1), 12 * S2, fill=BG, outline='#313244', width=S2)
    d.rounded_rectangle((x0, y0, x1, y0 + BARH), 12 * S2, fill=BAR); d.rectangle((x0, y0 + BARH - 12 * S2, x1, y0 + BARH), fill=BAR)
    for i, c in enumerate(['#ff5f57', '#febc2e', '#28c840']):
        cx = x0 + 18 * S2 + i * 20 * S2; cy = y0 + BARH // 2; r = 6 * S2
        d.ellipse((cx - r, cy - r, cx + r, cy + r), fill=c)
    t = 'rex-dispatch'; d.text(((x0 + x1) / 2 - d.textlength(t, font=ui) / 2, y0 + BARH / 2), t, font=ui, fill='#a6adc8', anchor='lm')
    ty = y0 + BARH + PAD
    for y in range(ROWS):
        line = screen.buffer[y]
        for x in range(COLS):
            c = line[x]; ch = c.data or ' '
            fg = color(c.fg, PAL['default']); bg = color(c.bg, BG)
            if c.reverse: fg, bg = BG, (fg if fg != PAL['default'] else '#cdd6f4')
            px, py = x0 + PAD + x * CW, ty + y * LH
            if bg != BG: d.rectangle((px, py, px + CW, py + LH), fill=bg)
            if ch != ' ': d.text((px, py + LH * 0.12), ch, font=monob if c.bold else mono, fill=fg)
    if caption:
        d.text((W / 2, y1 + CAPH / 2 + 4 * S2), caption, font=ui, fill='#cdd6f4', anchor='mm')
    return im.resize((W // S2, H_ // S2), Image.LANCZOS)

frames = []  # (image, seconds)
caption = ''
def snap():
    return '\n'.join(''.join((c.data or ' ') + c.fg + ('b' if c.bold else '') + ('r' if c.reverse else '')
                             for c in screen.buffer[y].values()) for y in range(ROWS)) + caption

last = [None, 0.0]
def pump(t):
    end = time.time() + t
    while time.time() < end:
        r, _, _ = select.select([fd], [], [], 0.04)
        # Read until the dashboard has finished drawing, so no frame is
        # caught half drawn.
        while r:
            try: data = os.read(fd, 65536)
            except OSError: return
            stream.feed(data.replace(b'\x1b[2m', b'\x1b[90m'))
            r, _, _ = select.select([fd], [], [], 0.03)
        s = snap()
        nowt = time.time()
        if s != last[0]:
            if frames: frames[-1][1] = nowt - last[1]
            frames.append([render(caption), 0.1]); last[0], last[1] = s, nowt
    if frames: frames[-1][1] = time.time() - last[1]

def say(text, t):
    global caption
    caption = text; pump(t)

def keys(s, gap=0.09):
    for ch in s:
        os.write(fd, ch.encode()); pump(gap)

# ── The story ────────────────────────────────────────────────────────────
pump(2.5); frames.clear(); last[0] = None
say('Every Rex session gets a cloud sandbox of its own, with Claude Code running', 2.6)
with lock:
    backends.insert(1, be('rexd-swift-hare-zr', 'pricing-page', '', 'working', age=timedelta(seconds=1)))
    backends[1].pop('summary', None)
say('⌘N in Rex: a fresh sandbox, copied from your template in seconds', 3.2)
with lock:
    backends[1]['summary'] = {'title': 'Draft the new pricing page', 'first_prompt': 'Draft a pricing page with three plans.',
                              'cost_usd': 0.21, 'updated_at': iso(timedelta(0))}
pump(2.2)
os.write(fd, b'\x1b[B'); pump(0.8)
say('^F forks a session: same files, same conversation, a second Claude', 0.8)
os.write(fd, b'\x06'); pump(4.2)
say('Closed sessions are archived. Type what you were doing to pick one back up', 1.2)
keys('slow reports query'); pump(1.6)
os.write(fd, b'\r'); pump(4.5)
say('github.com/jhleath/archil-rex', 3.0)

os.kill(pid, 9); srv.shutdown()
imgs = [f[0] for f in frames]
durs = [max(40, int(f[1] * 1000) // 10 * 10) for f in frames]
pal = imgs[0].quantize(colors=128, method=Image.Quantize.MEDIANCUT)
q = [im.quantize(palette=pal, dither=Image.Dither.NONE) for im in imgs]
q[0].save(os.path.join(OUT, 'demo.gif'), save_all=True, append_images=q[1:], duration=durs, loop=0, optimize=True, disposal=1)
print(len(frames), 'frames,', round(sum(durs) / 1000, 1), 's')
