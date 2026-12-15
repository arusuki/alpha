"""Build a repeatable architecture report from the current working tree."""
import argparse
import collections
from contextlib import ExitStack
import json
from pathlib import Path
import subprocess
import sys

import clones
import graph
import gate

HERE = Path(__file__).resolve().parent
# Fixed at the first scan of dcda33a. Never rebase the scale on HEAD.
ZERO_POINT = 400
LABELS = {
    'STATE_INVALID': '状态值或转换违反契约',
    'STATE_MISSING': '规定的转换或条件缺失',
    'STATE_WRITER': '未声明的字段或状态写入者',
    'IMPORT_API': '超出跨包接口约定',
    'IMPORT_DIRECTION': '包依赖方向越界',
    'IMPORT_REACH': '独立命令引入其他角色',
    'IMPORT_UNKNOWN': '新增包未分类',
    'RESPONSE_WRITE': '响应回调触发写入',
    'READ_WRITE': '查询命名的函数可达写入',
    'LOCK_IO': '持锁区禁止可达远程请求',
    'ROUTE': 'API 字面量散落多处',
    'ENTRY': '请求与后台任务共用状态写入点',
    'STATE': '状态字段的写入点分散',
    'SHARED': '多个包写同一张表',
    'HUB': '接收者跨文件聚集',
    'FANOUT': '直接调用目标过多',
    'COMPLEXITY': '单函数圈复杂度超限',
    'NESTING': '控制流嵌套超限',
    'SIMILAR': '函数结构相似度超限',
    'CLONE': '连续代码重复',
    'SQL': '重复 SQL',
    'SQL_UNRESOLVED': 'SQL 未完整展开或预编译失败',
    'STATE_UNKNOWN': '状态转换证明失败',
    'CALLBACK_UNKNOWN': '回调目标集不完整',
    'CALLBACK_AMBIGUOUS': '回调目标不唯一',
    'FIELDS': 'JSON 字段集合相似',
    'TABLE': '表结构相似',
    'ASSERT': '单值类型断言集中',
    'ZERO': '零值响应约定',
    'UI': '跨模块页面生命周期',
    'LONG_JS': '超长 JavaScript 行',
}


def project_score(count):
    return max(0, 100 * (ZERO_POINT - count) / ZERO_POINT)


def collect(binary, rules, historical=False):
    files = gate.sources()
    go = [p for p in files if p.suffix == '.go']
    if not go:
        raise ValueError('未找到 Go 源文件，请在仓库根目录运行')
    raw = subprocess.check_output([binary, *go])
    records = [json.loads(line) for line in raw.splitlines()]
    symbols = {f['Name'] for r in records for f in r['Functions'] or []}
    missing = sorted(set(rules['remote_calls']) - symbols)
    if missing and not historical:
        raise ValueError('远程调用入口不存在，请检查规则配置 ' + ', '.join(missing))
    if not 0 < rules['clone_similarity'] <= 1 or not 0 <= rules['field_jaccard'] <= 1:
        raise ValueError('相似度阈值无效')
    for key in ['duplicate_tokens', 'duplicate_lines', 'sql_min_chars', 'max_complexity', 'max_depth', 'clone_nodes']:
        if rules[key] < 1:
            raise ValueError(f'{key} 必须为正数')
    rules = dict(rules, imports=json.loads((HERE/'imports.json').read_text()),
                 state_contracts=json.loads((HERE/'state_contracts.json').read_text()),
                 tools=json.loads((HERE/'tools.json').read_text()))
    report = graph.analyze(records, files, rules)
    paths = [Path(r['File']) for r in records] + [p for p in files if p.suffix == '.js']
    def clone_hit(rule, subject, score, locations, detail, **extra):
        report['findings'].append(dict(rule=rule, subject=subject, score=score,
                                       locations=locations, detail=detail, **extra))
    report['duplication'] = clones.analyze(paths, rules, clone_hit)
    report['findings'].sort(key=lambda x: (x['rule'], -x['score'], x['subject'], x['locations']))
    report['passed'] = not report['findings']
    report['score'] = project_score(len(report['findings']))
    report['rules'] = rules
    report['labels'] = list(LABELS.items())
    report['files'] = dict(collections.Counter(p.suffix for p in files))
    report['files']['.go'] = len(records)
    return report


def measurements(report):
    result = {}
    for item in report['findings']:
        key = item['rule']+' '+item['subject']
        if item['rule'] in ('RESPONSE_WRITE', 'READ_WRITE'):
            for path in item['paths']:
                result[key+' → '+path[-1]['to']] = 1
        else:
            result[key] = result.get(key, 0) + item['score']
    return result


def compare(report, before):
    if report['rules'] != before['rules']:
        raise ValueError('规则或阈值不同，请用同一配置重新生成基线')
    old, new = measurements(before), measurements(report)
    return [dict(key=k, before=old.get(k, 0), after=new.get(k, 0))
            for k in sorted(old.keys() | new.keys()) if old.get(k) != new.get(k)]


def scan(args):
    binary = Path(args.binary).resolve()
    rules = json.loads(args.rules.read_text())
    base = before = None
    with ExitStack() as stack:
        if args.baseline:
            before = json.loads(args.baseline.read_text())
            if not isinstance(before, dict) or not isinstance(before.get('findings'), list):
                raise ValueError('基线必须是包含 findings 列表的检查报告')
        elif args.base_ref or args.changed:
            base = stack.enter_context(gate.snapshot(args.base_ref or 'HEAD'))
            with gate.in_tree(base):
                before = collect(binary, rules, historical=True)
        if args.staged:
            current = stack.enter_context(gate.snapshot(None))
            stack.enter_context(gate.in_tree(current))
        report = collect(binary, rules)
        if base:
            ranges = gate.modified_lines(base, gate.sources())
            for item in report['findings']:
                if loc := gate.touched_location(item, ranges, report['budgets']):
                    item['touched'] = loc
    if before is not None:
        report['changes'] = compare(report, before)
        report['baseline_score'] = project_score(len(before['findings']))
        if args.changed:
            report['incremental_passed'] = (
                len(report['findings']) <= len(before['findings'])
                and all(d['after'] < d['before'] for d in report['changes']))
    return report


def summary(report):
    score = f"{report['score']:.2f}/100"
    if 'baseline_score' in report:
        score += f"（{report['score'] - report['baseline_score']:+.2f}）"
    full = '通过' if report['passed'] else f"未通过 · {len(report['findings'])} 项违规"
    result = f'全量检查{full} · {score}'
    if 'incremental_passed' in report:
        result += ' · 增量检查' + ('通过' if report['incremental_passed'] else '未通过')
    return result


def render(report):
    hits = report['findings']
    callbacks = collections.Counter(c['status'] for c in report['callbacks'])
    machines = report['machines']
    out = ['# 项目静态检查 · '+report['summary'], '', '每项违规均使全量检查失败。路径表示静态可达。', '',
           f"识别 {len(report['callbacks'])} 个动态调用点。单目标 {callbacks['resolved']} 个，"
           f"多目标 {callbacks['ambiguous']} 个，未完整解析 {callbacks['unknown']} 个。",
           f"检查 {len(machines)} 个字段的 {sum(m['writes'] for m in machines.values())} 个写入事件，"
           f"其中 {sum(m.get('unproven', 0) for m in machines.values())} 个无法证明合法，按错误处理。", '',
           '| 规则 | 检查项 | 数量 |', '| --- | --- | ---: |']
    groups = {k: [x for x in hits if x['rule'] == k] for k in LABELS}
    for k, title in LABELS.items():
        out.append(f'| {k} | {title} | {len(groups[k])} |')
    if 'changes' in report:
        out.extend(['', '## 与基线相比', ''])
        for d in report['changes']:
            out.append(f"- `{d['key']}` {d['before']} → {d['after']}")
    for k, title in LABELS.items():
        out.extend(['', f'## {k} · {title}', ''])
        for x in groups[k]:
            marker = f"本次涉及 `{x['touched']}` · " if 'touched' in x else ''
            out.append(f"- {marker}**{x['score']}** `{x['subject']}` {x['detail']}")
            for path in x.get('paths', []):
                out.append('  - ' + path[0]['loc'] + ' · ' + ' → '.join([path[0]['from']]+[p['to'] for p in path]))
            if 'fields' in x:
                out.append('  - ' + ', '.join(x['fields']))
            sites = x['locations']
            out.append('  - ' + ', '.join(f'`{v}`' for v in sites[:8]) +
                       (f' 等 {len(sites)} 处' if len(sites) > 8 else ''))
            if k == 'STATE':
                for e in report['states'][x['subject']]:
                    targets = e.get('targets') or [e['target']]
                    out.append(f"  - `{e['writer']}` {e['guard']} → {targets} · {e['check']} · {e['loc']}")
    return '\n'.join(out)+'\n'


def main():
    p = argparse.ArgumentParser()
    p.add_argument('--binary', default='bin/archcheck')
    p.add_argument('--rules', type=Path, default=HERE/'rules.json')
    p.add_argument('--out', type=Path, default=Path('bin/check'))
    p.add_argument('--changed', action='store_true', help='拒绝新增或恶化的违规，默认与 HEAD 比较')
    p.add_argument('--staged', action='store_true', help='检查 Git 暂存区')
    compare_to = p.add_mutually_exclusive_group()
    compare_to.add_argument('--baseline', type=Path)
    compare_to.add_argument('--base-ref')
    args = p.parse_args()
    dest = args.out
    if args.baseline and args.baseline.resolve() == (dest/'report.json').resolve():
        p.error('基线和输出文件必须不同')
    report = scan(args)
    report['summary'] = summary(report)
    dest.mkdir(parents=True, exist_ok=True)
    data = json.dumps(report, ensure_ascii=False, sort_keys=True, indent=2)
    (dest/'report.json').write_text(data+'\n')
    (dest/'report.md').write_text(render(report))
    template = HERE/'viewer.html'
    (dest/'index.html').write_text(template.read_text().replace('__REPORT__', data.replace('<', r'\u003c')))
    print(f"{len(report['functions'])} 个函数及回调 · {len(report['tables'])} 张表 · {len(report['edges'])} 条关系")
    if not args.changed:
        for k, title in LABELS.items():
            group = [x for x in report['findings'] if x['rule'] == k]
            print(f'{k:21} {len(group):4}  {title}  {group[0]["subject"] if group else ""}')
    for item in report['findings']:
        if item.get('touched'):
            print(f"本次涉及 {item['rule']} {item['subject']} · {item['touched']}")
    print(f'关系图见 {dest}/index.html，报告见 {dest}/report.md 和 {dest}/report.json')
    for d in report.get('changes', []):
        label = '新增或恶化' if d['after'] > d['before'] else '改善'
        print(f"{label} {d['key']} {d['before']} → {d['after']}")
    print(report['summary'])
    return 0 if report.get('incremental_passed', report['passed']) else 1


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as exc:
        print(f'检查失败，{exc}', file=sys.stderr)
        sys.exit(2)
