"""Run application tests with SQLite transition observation in a Go build overlay."""
from collections import Counter
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

HERE = Path(__file__).resolve().parent
DB = Path('internal/platform/database.go').resolve()


def evaluate(lines, contracts):
    seen = Counter(tuple(json.loads(line)) for line in lines)
    if not seen:
        raise ValueError('未捕获状态写入，请检查测试范围和连接挂载')
    evidence = []
    for (field, old, new, loc), count in sorted(seen.items()):
        spec = contracts[field]
        allowed = spec['initial'] if old == 'INSERT' else spec['transitions'].get(old, [])
        evidence.append(dict(field=field, before=old, after=new, loc=loc, count=count, legal=new in allowed))
    return evidence


def main():
    contracts = json.loads((HERE/'state_contracts.json').read_text())
    if not all(re.fullmatch(r'\w+\.\w+', field) for field in contracts):
        raise ValueError('状态字段名无效')
    with tempfile.TemporaryDirectory() as tmp:
        overlay = Path(tmp)/'overlay.json'
        trace = Path(tmp)/'events.jsonl'
        files = {str(DB.with_name('archcheck_observe.go')): str(HERE/'observe.go.txt')}
        for source, anchor in (
            (DB, 'return &Database{db, directory}, nil'),
            (DB.with_name('upgrade.go'), 'return &Database{SQL: db, Directory: directory}, nil'),
        ):
            raw = source.read_text()
            if raw.count(anchor) != 1:
                raise ValueError(f'{source.name} 结构已变化，请更新测试观测点')
            patched = Path(tmp)/source.name
            hook = 'if err := observeStates(db); err != nil { db.Close(); return nil, err }\n'
            patched.write_text(raw.replace(anchor, hook+anchor))
            files[str(source)] = str(patched)
        overlay.write_text(json.dumps({'Replace': files}))
        env = dict(os.environ, ALPHA_STATE_TRACE=str(trace), ALPHA_STATE_FIELDS=','.join(contracts))
        run = subprocess.run(['go', 'test', '-count=1', '-overlay', overlay,
                              './internal/bastion', './internal/cluster',
                              './internal/members', './internal/storage'], env=env)
        if not trace.exists():
            sys.exit('未生成运行期证据，请检查 Go 测试输出')
        evidence = evaluate(trace.read_text().splitlines(), contracts)
    dest = Path('bin/check/observed.json')
    dest.parent.mkdir(exist_ok=True, parents=True)
    dest.write_text(json.dumps(evidence, ensure_ascii=False, indent=2)+'\n')
    unique = {(e['field'], e['before'], e['after']) for e in evidence}
    bad = [e for e in evidence if not e['legal']]
    print(f'捕获 {len(unique)} 种转换，涉及 {len({e[0] for e in unique})} 个字段。详见 {dest}')
    for e in bad:
        print(f"{e['loc']} {e['field']} {e['before']} → {e['after']} × {e['count']}")
    return run.returncode or int(bool(bad))


if __name__ == '__main__':
    sys.exit(main())
