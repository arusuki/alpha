"""Format changed Go files without ever writing to the Git index."""
import os
from pathlib import Path
import subprocess
import sys


def git_paths(*args):
    output = subprocess.check_output(['git', *args, '-z', '--', '*.go'])
    return {os.fsdecode(p) for p in output.split(b'\0') if p}


def selected(staged):
    files = git_paths('diff', '--cached', '--name-only', '--diff-filter=ACMR')
    dirty = git_paths('diff', '--name-only')
    if staged:
        # pre-commit normally hides unstaged changes. Refuse to rewrite a
        # partially staged file when this target is invoked directly.
        overlap = files & dirty
        if overlap:
            sys.exit('部分暂存的文件仍有未暂存改动，未格式化：' + ', '.join(sorted(overlap)))
    else:
        files.update(dirty)
        files.update(git_paths('ls-files', '--others', '--exclude-standard'))
    return [p for p in sorted(files) if Path(p).is_file() and not Path(p).is_symlink()]


def main(mode, blocks, lint):
    paths = selected(mode == 'fmt-staged')
    if not paths:
        return
    subprocess.run([blocks, '-w', '--', *paths], check=True)
    subprocess.run([lint, 'fmt', '--', *paths], check=True)


if __name__ == '__main__':
    try:
        main(*sys.argv[1:])
    except subprocess.CalledProcessError as error:
        sys.exit(error.returncode)
