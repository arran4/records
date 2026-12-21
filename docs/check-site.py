"""Check a built Pages site, including project-prefix links and fragment targets."""
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import unquote, urljoin, urlsplit
import sys

BASE = "https://arran4.github.io/records/"
ROOT = Path(__file__).resolve().parent / "public"

class Document(HTMLParser):
    def __init__(self, path):
        super().__init__()
        self.links = []
        self.anchors = set()
        self.feed(path.read_text(encoding="utf-8"))

    def handle_starttag(self, tag, attrs):
        values = dict(attrs)
        if "id" in values:
            self.anchors.add(values["id"])
        self.links.extend(values[key] for key in ("href", "src") if values.get(key))

pages = {path: Document(path) for path in ROOT.rglob("*.html")}
errors = []
for required in ("index.html", "docs/getting-started/index.html",
                 "docs/configuration/index.html", "docs/connections/index.html",
                 "docs/setup/index.html", "docs/development/index.html", "openapi.yaml"):
    if not (ROOT / required).is_file():
        errors.append(f"Missing required output: {required}")

for path, page in pages.items():
    origin = urljoin(BASE, path.relative_to(ROOT).as_posix())
    for link in page.links:
        url = urlsplit(urljoin(origin, link))
        if url.scheme not in ("http", "https") or url.netloc != urlsplit(BASE).netloc:
            continue
        if not url.path.startswith("/records/"):
            # Explicit links to other sites on the same account may be intentional.
            if link.startswith("/") and not link.startswith("//"):
                errors.append(f"{path}: link escapes project prefix: {link}")
            continue
        target = ROOT / unquote(url.path.removeprefix("/records/"))
        if target.is_dir():
            target /= "index.html"
        if not target.is_file():
            errors.append(f"{path}: missing target: {link}")
        elif url.fragment and target in pages and unquote(url.fragment) not in pages[target].anchors:
            errors.append(f"{path}: missing fragment: {link}")

if (ROOT / "openapi.yaml").is_file() and (ROOT / "openapi.yaml").read_bytes() != (ROOT.parent / "openapi.yaml").read_bytes():
    errors.append("Published OpenAPI differs from canonical contract")
if errors:
    print("\n".join(errors), file=sys.stderr)
    sys.exit(1)
print(f"Checked {len(pages)} HTML pages, project-relative links, fragments and OpenAPI.")
