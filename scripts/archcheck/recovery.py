"""Correlate transaction side effects and eager error handling with SQL evidence."""
from collections import defaultdict


def analyze(functions, edges, states, emit):
    reads, deletes, changes = defaultdict(list), defaultdict(list), defaultdict(list)
    for e in edges:
        if e.get('delete'):
            deletes[e['from'], e['to']].append(e['loc'])
        if e['kind'] == 'read':
            for col in e.get('columns', ()):
                reads[e['from'], e['to']+'.'+col].append(e['loc'])
    for field, events in states.items():
        for e in events:
            if e['guard'] not in ('INSERT', '*') and e['target'] != e['guard']:
                changes[e['writer']].append((field, e))

    for caller, fn in functions.items():
        file = fn['file']
        by_tx = defaultdict(list)
        for effect in fn.get('Published', ()):
            by_tx[effect['Transaction']].append(effect)
        for line, effects in by_tx.items():
            targets = sorted({v['Target'] for v in effects})
            locs = [f"{file}:{line}"]+[v['Loc'] for v in effects]
            emit('TX_PUBLISH', caller, len(effects), locs,
                 '回滚无法撤销事务回调中的操作 · '+', '.join(targets))
        for pair in fn.get('Unchecked', ()):
            first, second = pair['First'], pair['Second']
            op = first['Target']
            for field, event in changes.get(second['Target'] or caller, ()):
                if not second['Target']:
                    line = int(event['loc'].rsplit(':', 1)[1])
                    if not second['Line'] <= line <= second['End']:
                        continue
                table = field.split('.')[0]
                evidence = deletes.get((op, 'db:'+table)) or reads.get((op, 'db:'+field))
                if not evidence:
                    continue
                locs = [f"{file}:{first['Line']}", f"{file}:{second['Line']}", event['loc'], *evidence]
                emit('STATE_ACK_ERROR', op+' / '+field, 1, locs,
                     f"{caller} 未确认前一调用成功就执行 {event['writer']} 的 {event['guard']} → {event['target']}。"
                     '前一调用读取该状态或删除该表记录，需核对失败后能否继续处理。', node=caller)
