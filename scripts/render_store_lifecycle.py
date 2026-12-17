"""Embed store/lifecycle_common.sh into the store edition's lifecycle scripts."""

from pathlib import Path

root = Path(__file__).resolve().parents[1]
common = (root / "store/lifecycle_common.sh").read_text()
begin, end = "# BEGIN STORE LIFECYCLE COMMON\n", "# END STORE LIFECYCLE COMMON\n"
for path in sorted((root / "store/cmd").iterdir()):
    text = path.read_text()
    if begin not in text:
        continue
    before, rest = text.split(begin, 1)
    _, after = rest.split(end, 1)
    path.write_text(before + begin + common + end + after)
