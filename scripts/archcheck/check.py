"""Build a repeatable architecture report from the current working tree."""
import argparse
import collections
from contextlib import ExitStack
import json
from pathlib import Path
import subprocess
import sys
from typing import NamedTuple

import behavior
import clones
import graph
import gate
import organization

HERE = Path(__file__).resolve().parent
# Fixed at the first scan of dcda33a. Never rebase the scale on HEAD.
ZERO_POINT = 400


class Rule(NamedTuple):
    label: str
    repair: str = ''
    required: bool = False
    show: bool = False


RULES = {
    'TX_PUBLISH': Rule('事务提交前修改共享状态或通知外部', '在事务中只收集局部结果。提交成功后再更新共享状态，提交失败时保留重试途径，补回滚测试。'),
    'STATE_ACK_ERROR': Rule('未确认前序调用成功就推进关联状态', '区分已落库的业务失败和未提交的结果。只有确认任务结束后才清理标记，验证写入失败后仍可恢复。'),
    'DB_MIRROR': Rule('触发器双向复制字段', '确定字段的唯一数据源，优先通过查询读取派生值，保留唯一性和并发写入约束。'),
    'CALLBACK_MIXED': Rule('同一方法混用字段回调和直接调用', '核对回调与直调是否应共用入口，统一依赖传递方式，检查测试替换能否覆盖实际调用路径。'),
    'DB_BOUNDARY': Rule('跨包直读业务表', '先查资源索引里的读写入口，复用已有投影或注入查询接口，避免引入反向依赖。', show=True),
    'JS_UNUSED': Rule('前端导出或绑定缺少生产引用', show=True),
    'JS_SHARED': Rule('多个模块写同一状态', '确定唯一的状态写入模块。页面切换、重置和后台更新也要经过同一入口。', required=True, show=True),
    'JS_API_HUB': Rule('单模块聚集多个 API 资源', '按资源定位调用方，先收拢同一资源的请求和状态更新，再检查页面是否只做编排。', show=True),
    'CLIENT_MODEL': Rule('跨语言重复计算候选', required=True, show=True),
    'JS_HUB': Rule('同一状态对象包含多个独立写入组', show=True),
    'UI_REGISTRY': Rule('页面注册契约不完整', show=True),
    'API_CONTRACT': Rule('路由、实现与消费者不一致', required=True, show=True),
    'API_METHOD': Rule('调用方法与服务端不符', show=True),
    'API_UNUSED': Rule('内部接口缺少生产调用方', '核对方法、路径和调用方。清理旧入口与无效测试，外部契约在 Go 源码中按方法和完整路径声明。', show=True),
    'API_HINT': Rule('外部接口声明无效', show=True),
    'API_TEST': Rule('测试请求的 API 资源或方法未识别', show=True),
    'API_MOCK': Rule('测试响应与服务端字段不符', show=True),
    'GO_TEST_ONLY': Rule('仅测试引用的 Go 导出函数', '优先通过真实生产入口测试。仅供测试使用的辅助方法可移入测试文件。', show=True),
    'STATE_INVALID': Rule('状态值或转换违反契约', required=True),
    'STATE_MISSING': Rule('规定的转换或条件缺失'),
    'STATE_WRITER': Rule('同一状态转换有多个写入者', required=True),
    'IMPORT_API': Rule('超出跨包接口约定'),
    'IMPORT_DIRECTION': Rule('包依赖方向越界', '将共同依赖下沉或注入小接口，验证命令依赖图。'),
    'IMPORT_REACH': Rule('独立命令引入其他角色', '沿最短路径切断跨角色依赖，复查独立命令的传递依赖。'),
    'IMPORT_UNKNOWN': Rule('新增包未分类'),
    'RESPONSE_WRITE': Rule('响应回调触发写入', '把写操作移出响应回调，验证重放响应不会重复提交。', required=True),
    'READ_WRITE': Rule('只读函数或请求可达写入', '分离查询和写入，验证只读请求不写库、不落盘、不下发更新。', required=True),
    'LOCK_IO': Rule('持锁可达远程请求或外部命令', '锁内取快照，锁外请求，重新上锁校验版本。补慢节点和并发修改测试。', required=True),
    'ROUTE': Rule('API 字面量散落多处'),
    'ENTRY': Rule('请求与后台任务共用状态写入点', '确认谁负责状态转换。让 HTTP 与后台入口提交同一命令，验证并发、取消和重试。'),
    'STATE': Rule('状态字段的写入点分散', '收拢到状态转换入口，保留事务边界与前态条件。'),
    'SHARED': Rule('多个包写同一张表', '指定表的写入模块，其他调用方使用同一事务接口。'),
    'HUB': Rule('接收者职责聚集', '按拥有的状态、锁与生命周期提取独立组件，避免把方法改写成传入同一对象的函数。'),
    'FANOUT': Rule('直接调用目标过多', '将同一职责的调用交给其所属模块，删除平行实现。'),
    'COMPLEXITY': Rule('单函数圈复杂度超限', '先删除失用分支，再按职责提取有独立输入输出的操作。'),
    'NESTING': Rule('控制流嵌套超限'),
    'SIMILAR': Rule('函数结构相似度超限'),
    'CLONE': Rule('连续代码重复'),
    'SQL': Rule('重复 SQL'),
    'SQL_UNRESOLVED': Rule('SQL 未完整展开或预编译失败'),
    'STATE_UNKNOWN': Rule('状态转换证明失败', '用条件 UPDATE 明确前态，检查受影响行数，补失败回滚和竞争测试。', required=True),
    'CALLBACK_UNKNOWN': Rule('回调目标集不完整', '明确回调绑定与空值处理，补齐组装入口。'),
    'CALLBACK_AMBIGUOUS': Rule('回调目标不唯一', '检查是否混用了不同职责的回调，确认真实调用目标。'),
    'FIELDS': Rule('JSON 字段集合相似'),
    'TABLE': Rule('表结构相似'),
    'ASSERT': Rule('单值类型断言集中'),
    'ZERO': Rule('零值响应约定'),
    'UI': Rule('跨模块页面生命周期'),
    'LONG_JS': Rule('超长 JavaScript 行'),
    'QUEUE_MIXED': Rule('同步请求与后台慢操作共用队列', '分开同步请求和后台慢操作的执行队列。验证后台阻塞时请求仍能完成，并保持同一资源的串行约束。', required=True, show=True),
    'DB_SCHEMA_OWNER': Rule('建表与读写职责分离在不同包', '把建表和日常读写交给同一模块。核对初始化与迁移复用关系，验证已有数据保留。', required=True, show=True),
    'IMPORT_SURFACE_STALE': Rule('跨包接口契约含未使用符号', '清理失用的符号许可。保留空列表以禁止该包对的直接引用。', show=True),
    'STATE_CONTRACT_STALE': Rule('状态契约字段不存在', '核对当前表结构。仅在字段确已移除时清理过期契约。', show=True),
    'JS_PACKED': Rule('同一行包含过多语句', '将同一行的多条操作按执行顺序分行，保留原有控制流。', show=True),
    'JS_GLOBAL_LEAK': Rule('仅文件内部使用的顶层声明', '将仅模块内部使用的声明移入局部作用域，验证其他脚本仍能使用公开入口。', show=True),
    'JS_POLL_LIFECYCLE': Rule('页面轮询缺少可见性控制', '隐藏页面时停止对应轮询，恢复时只启动一次。用模拟时钟验证不同实例互不影响。', required=True, show=True),
}
LABELS = {name: rule.label for name, rule in RULES.items()}


def project_score(count):
    return max(0, 100 * (ZERO_POINT - count) / ZERO_POINT)


def collect(binary, rules, config=HERE):
    files = gate.sources()
    go = [p for p in files if p.suffix == '.go']
    if not go:
        raise ValueError('未找到 Go 源文件，请在仓库根目录运行')
    tests = gate.test_sources()
    raw = subprocess.check_output([binary, *go, *(p for p in tests if p.suffix == '.go')])
    records = [json.loads(line) for line in raw.splitlines()]
    evidence = [r for r in records if r['File'].endswith('_test.go')]
    records = [r for r in records if not r['File'].endswith('_test.go')]
    if not 0 < rules['clone_similarity'] <= 1 or not 0 <= rules['field_jaccard'] <= 1:
        raise ValueError('相似度阈值无效')
    for key in ['max_state_groups', 'max_api_domains', 'shared_fields', 'duplicate_tokens', 'duplicate_lines', 'sql_min_chars', 'max_complexity', 'max_depth', 'clone_nodes']:
        if rules[key] < 1:
            raise ValueError(f'{key} 必须为正数')
    for key, minimum in [('hub_max_methods', 1), ('packed_min_statements', 2)]:
        if type(rules[key]) is not int or rules[key] < minimum:
            raise ValueError(f'{key} 必须是至少为 {minimum} 的整数')
    rules = dict(rules, imports=gate.read_policy(config/'imports.json'),
                 state_contracts=gate.read_policy(config/'state_contracts.json'),
                 tools=json.loads((HERE/'tools.json').read_text()))
    report = graph.analyze(records, files, rules, evidence, [p for p in tests if p.suffix == '.py'])
    report['resources'] = organization.index(report['edges'])
    paths = [Path(r['File']) for r in records] + [p for p in files if p.suffix == '.js']
    def clone_hit(rule, subject, score, locations, detail, **extra):
        report['findings'].append(dict(rule=rule, subject=subject, score=score,
                                       locations=locations, detail=detail, **extra))
    report['duplication'] = clones.analyze(paths, rules, clone_hit)
    report['findings'].sort(key=lambda x: (x['rule'], -x['score'], x['subject'], x['locations']))
    for finding in report['findings']:
        if repair := RULES[finding['rule']].repair:
            finding['repair'] = repair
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
            if item['rule'] == 'LOCK_IO':
                for path in item['paths']:
                    target = key+' → '+path[-1]['to']
                    result[target] = result.get(target, 0) + 1
    return result


def compare(report, before):
    if report['rules'] != before['rules']:
        raise ValueError('规则或阈值不同，请用同一配置重新生成基线')
    old, new = measurements(before), measurements(report)
    return [dict(key=k, before=old.get(k, 0), after=new.get(k, 0))
            for k in sorted(old.keys() | new.keys()) if old.get(k) != new.get(k)]


def classify(report, before):
    old = collections.Counter()
    new = collections.Counter()
    for data, totals in ((before, old), (report, new)):
        for item in data['findings']:
            totals[item['rule'], item['subject']] += item['score']
    for item in report['findings']:
        key = item['rule'], item['subject']
        if item.get('touched') and old[key] and new[key] == old[key]:
            item['unchanged'] = True
            item['must_repair'] = item.get('must_repair', False) or RULES[item['rule']].required


def scan(args):
    binary = Path(args.binary).resolve()
    base = before = None
    with ExitStack() as stack:
        current = stack.enter_context(gate.snapshot(None)) if args.staged else None
        config = (current or Path.cwd())/'scripts/archcheck'
        rules = gate.read_policy(args.rules or config/'rules.json')
        if args.baseline:
            before = json.loads(args.baseline.read_text())
            if not isinstance(before, dict) or not isinstance(before.get('findings'), list):
                raise ValueError('基线必须是包含 findings 列表的检查报告')
        elif args.base_ref or args.changed:
            base = stack.enter_context(gate.snapshot(args.base_ref or 'HEAD'))
            with gate.in_tree(base):
                before = collect(binary, rules, config=config)
        if args.staged:
            stack.enter_context(gate.in_tree(current))
        report = collect(binary, rules, config=config)
        if args.behavior:
            report['behavior'] = behavior.verify()
        if base:
            ranges = gate.mark_touched(report, before, base)
            report['affected'] = list(organization.affected(report['resources'], ranges))
    if before is not None:
        classify(report, before)
        report['changes'] = compare(report, before)
        report['baseline_score'] = project_score(len(before['findings']))
        if args.changed:
            report['incremental_passed'] = (
                not any(f.get('must_repair') for f in report['findings'])
                and len(report['findings']) <= len(before['findings'])
                and all(d['after'] < d['before'] for d in report['changes']))
    if not all(t['passed'] for t in report.get('behavior', {}).values()):
        report['passed'] = False
        if args.changed:
            report['incremental_passed'] = False
    return report


def summary(report):
    score = f"{report['score']:.2f}/100"
    if 'baseline_score' in report:
        score += f"（{report['score'] - report['baseline_score']:+.2f}）"
    full = '通过' if report['passed'] else f"未通过 · {len(report['findings'])} 项违规"
    result = f'全量检查{full} · {score}'
    if 'incremental_passed' in report:
        result += ' · 增量检查' + ('通过' if report['incremental_passed'] else '未通过')
    if 'behavior' in report:
        ok = sum(t['passed'] for t in report['behavior'].values())
        result += f" · 行为契约 {ok}/{len(report['behavior'])}"
    return result


def guidance(report):
    if report.get('policy_changes'):
        yield '契约变更 · 父提交已按新规则重扫，分差含口径变化 · '+', '.join(report['policy_changes'])
    for name, test in report.get('behavior', {}).items():
        if not test['passed']:
            yield f"行为契约失败 · {name} · {test['command']}"
    for x in report['findings']:
        if x.get('unchanged'):
            action = '必须改善' if x['must_repair'] else '涉及的旧问题未改善'
            yield f"{action} · {x['rule']} {x['subject']} · {x['touched']} · {x.get('repair', x['detail'])}"


def render(report):
    hits = report['findings']
    callbacks = collections.Counter(c['status'] for c in report['callbacks'])
    machines = report['machines']
    out = ['# 项目静态检查 · '+report['summary'], '', '每项违规均使全量检查失败。路径表示静态可达。', '',
           f"识别 {len(report['callbacks'])} 个动态调用点。单目标 {callbacks['resolved']} 个，"
           f"多目标 {callbacks['ambiguous']} 个，未完整解析 {callbacks['unknown']} 个。",
           f"检查 {len(machines)} 个字段的 {sum(m['writes'] for m in machines.values())} 个写入事件，"
           f"其中 {sum(m.get('unproven', 0) for m in machines.values())} 个无法证明合法，按错误处理。", '',
           '']
    if notes := list(guidance(report)):
        out.extend(['## 本次处理', '', *('- '+line for line in notes), ''])
    out.extend(['| 规则 | 检查项 | 数量 |', '| --- | --- | ---: |'])
    groups = {k: [x for x in hits if x['rule'] == k] for k in LABELS}
    for k, title in LABELS.items():
        out.append(f'| {k} | {title} | {len(groups[k])} |')
    if 'changes' in report:
        out.extend(['', '## 与基线相比', ''])
        for d in report['changes']:
            out.append(f"- `{d['key']}` {d['before']} → {d['after']}")
    for k, title in LABELS.items():
        out.extend(['', f'## {k} · {title}', ''])
        if groups[k] and RULES[k].repair:
            out.extend(['建议 · '+RULES[k].repair, ''])
        for x in groups[k]:
            marker = f"本次涉及 `{x['touched']}` · " if 'touched' in x else ''
            out.append(f"- {marker}**{x['score']}** `{x['subject']}` {x['detail']}")
            for field, users in sorted(x.get('field_users', {}).items()):
                out.append(f"  - 字段 `{field}` · "+'、'.join(users))
            for path in x.get('paths', []):
                steps = [f"等待 {p['to']}（{p['handler']}）" if p['kind'] == 'wait' else p['to'] for p in path]
                out.append('  - ' + path[0]['loc'] + ' · ' + ' → '.join([path[0]['from'], *steps]))
            if 'fields' in x:
                out.append('  - ' + ', '.join(x['fields']))
            sites = x['locations']
            out.append('  - ' + ', '.join(f'`{v}`' for v in sites[:8]) +
                       (f' 等 {len(sites)} 处' if len(sites) > 8 else ''))
            if k == 'STATE':
                for e in report['states'][x['subject']]:
                    targets = e.get('targets') or [e['target']]
                    out.append(f"  - `{e['writer']}` {e['guard']} → {targets} · {e['check']} · {e['loc']}")
    out.extend(organization.section(report))
    return '\n'.join(out)+'\n'


def main():
    p = argparse.ArgumentParser()
    p.add_argument('--binary', default='bin/archcheck')
    p.add_argument('--rules', type=Path)
    p.add_argument('--out', type=Path, default=Path('bin/check'))
    p.add_argument('--changed', action='store_true', help='拒绝新增或恶化的违规，默认与 HEAD 比较')
    p.add_argument('--behavior', action='store_true', help='验证候选版本的行为契约')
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
        if RULES[item['rule']].show and (
                not args.changed or item.get('touched') or any(
                    c['key']==item['rule']+' '+item['subject'] and c['after']>c['before']
                    for c in report.get('changes', []))):
            print(f"{item['rule']} {item['subject']} · {item['locations'][0]} · {item['detail']}")
    if report.get('affected'):
        print(f"本次涉及 {len(report['affected'])} 个资源 · 详见报告的资源与调用方")
        for key in report['affected'][:6]:
            print(key+' · '+organization.describe(report['resources'][key]))
    for note in guidance(report):
        print(note)
    for item in report['findings']:
        if item.get('touched') and not item.get('unchanged'):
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
    except (OSError, ValueError, KeyError, SyntaxError, subprocess.CalledProcessError) as exc:
        print(f'检查失败，{exc}', file=sys.stderr)
        sys.exit(2)
