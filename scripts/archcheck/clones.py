"""Normalize jscpd pairs. Never persist raw fragments or absolute checkout paths."""
import json
from pathlib import Path
import subprocess
import tempfile

from database import digest

BINARY = Path(__file__).resolve().parents[2]/'bin/arch-tools/jscpd'


def violation(pair, rules):
    if pair['kind'] == 'exact':
        if pair['tokens'] >= rules['duplicate_tokens'] and pair['lines'] >= rules['duplicate_lines']:
            return 'CLONE'
    elif pair['kind'] == 'similar' and pair.get('method') == 'ast':
        size = min(pair['firstFile']['nodes'], pair['secondFile']['nodes'])
        if size >= rules['clone_nodes'] and pair['similarity'] >= rules['clone_similarity']:
            return 'SIMILAR'
    else:
        raise ValueError(f"不支持的 jscpd 输出 {pair['kind']}")
    return None


def analyze(paths, rules, emit):
    if not paths:
        return {}
    names = {p.resolve(): str(p) for p in paths}
    with tempfile.TemporaryDirectory() as tmp:
        cmd = [BINARY, '--min-tokens', str(rules['duplicate_tokens']), '--min-lines',
               str(rules['duplicate_lines']), '--similarity='+str(rules['clone_similarity']),
               '--min-nodes', str(rules['clone_nodes']), '--reporters', 'json', '--absolute',
               '--no-gitignore', '--silent', '--output', tmp, *names]
        subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL)
        data = json.loads((Path(tmp)/'jscpd-report.json').read_text())
    for pair in data['duplicates']:
        rule = violation(pair, rules)
        if rule is None:
            continue
        locations = sorted(f"{names[Path(site['name']).resolve()]}:{site['start']}-{site['end']}"
                           for site in (pair['firstFile'], pair['secondFile']))
        tokens = pair['tokens']
        if rule == 'SIMILAR':
            sizes = [pair[k]['nodes'] for k in ('firstFile', 'secondFile')]
            detail = (f"AST 节点 {sizes[0]} / {sizes[1]}，结构相似度 {pair['similarity']:.1%}"
                      f" ≥ {rules['clone_similarity']:.1%}")
        else:
            detail = f"连续重复 {pair['lines']} 行"
        files = [loc.split(':')[0] for loc in locations]
        key = ' ~ '.join(files)+' #'+digest(pair['fragment'])
        emit(rule, key, tokens, locations, f'{detail}，{tokens} tokens',
             similarity=pair.get('similarity', 1.0))
    return data['statistics']['total']
