"""Read literal Python HTTP fixtures without importing or running tests."""
import ast
from collections import defaultdict


def literal(node):
    return node.value if isinstance(node, ast.Constant) else None


def keys(node):
    if isinstance(node, ast.Dict):
        names = [literal(k) for k in node.keys]
    elif (isinstance(node, ast.Call) and isinstance(node.func, ast.Name)
          and node.func.id == 'dict' and not node.args):
        names = [kw.arg for kw in node.keywords]
    else:
        return set()
    return set(names) if all(isinstance(name, str) for name in names) else set()


def success_fields(stmt, receiver):
    # Direct return of a handler method with a literal payload and optional status.
    if not isinstance(stmt, ast.Return) or not isinstance(stmt.value, ast.Call):
        return
    call = stmt.value
    if not isinstance(call.func, ast.Attribute) or not isinstance(call.func.value, ast.Name):
        return
    if call.func.value.id != receiver or not 1 <= len(call.args) <= 2:
        return
    if any(kw.arg != 'status' for kw in call.keywords):
        return
    status = call.args[1] if len(call.args) > 1 else next((kw.value for kw in call.keywords), None)
    if status is not None and (not isinstance(literal(status), int) or literal(status)//100 != 2):
        return
    return keys(call.args[0])


def responses(path):
    tree = ast.parse(path.read_bytes(), filename=str(path))
    for fn in ast.walk(tree):
        if not isinstance(fn, ast.FunctionDef) or not fn.name.startswith('do_') or not fn.args.args:
            continue
        for branch in ast.walk(fn):
            if not isinstance(branch, ast.If):
                continue
            test = branch.test
            if not isinstance(test, ast.Compare) or len(test.ops) != 1 or not isinstance(test.ops[0], ast.Eq):
                continue
            route = literal(test.comparators[0])
            if not isinstance(route, str) or not route.startswith('/api/'):
                continue
            for stmt in branch.body:
                fields = success_fields(stmt, fn.args.args[0].arg)
                if fields:
                    yield fn.name[3:]+' '+route.split('?')[0], fields, f'{path}:{stmt.lineno}'


def analyze(files, served, shapes, edge, emit):
    for file in files:
        stale = defaultdict(list)
        for key, fields, loc in responses(file):
            if key not in shapes:
                continue
            edge(str(file), key, 'mock', loc)
            for field in sorted(fields - shapes[key]):
                stale[key, field].append(loc)
        for (key, field), sites in stale.items():
            emit('API_MOCK', f'{key} / {file} / {field}', len(sites), sites+sorted(served[key]),
                 f'模拟成功响应含服务端未返回的字段 {field}。已识别字段 '+
                 ', '.join(sorted(shapes[key])), node=key)
