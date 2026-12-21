"""Generate an allowlist-friendly static fragment from the offline quick start."""
from html import escape
from pathlib import Path
import re
import sys
from markdown_it import MarkdownIt

root = Path(__file__).resolve().parents[1]
version = re.search(r'const version = "([^"]+)"', (root/'config.go').read_text())[1]
title, *parts = re.split(r"^## (.+)$", (root/'docs/QUICKSTART.md').read_text(), flags=re.M)
md = MarkdownIt("commonmark", {"html": False})
menu, body = [], []
for key, label, content in zip(("start", "cp", "client", "mount", "large", "bundle"),
                               parts[::2], parts[1::2], strict=True):
    menu.append(f'<a href="#{key}">{escape(label)}</a>')
    intro, *details = re.split(r"^### (.+)$", content, flags=re.M)
    html = md.render(intro)
    for summary, note in zip(details[::2], details[1::2], strict=True):
        html += f'<details><summary>{escape(summary)}</summary>{md.render(note)}</details>'

    html = re.sub(r'<code class="language-\w+">', '<code>', html)
    body.append(f'<article id="{key}"><h2>{escape(label)}</h2>{html}</article>')
page = (md.render(title) + '<div class="guide rules"><aside>' + ''.join(menu)
        + '</aside><div>' + ''.join(body) + '<small>Bucketport v' + version + '</small></div></div>\n')
path = root/'guide/index.html'
if '--check' in sys.argv:
    if path.read_text() != page:
        sys.exit("Run python3 scripts/render-guide.py")
else:
    path.write_text(page)
