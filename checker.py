"""Finds imports that must fail, by reading the code without running it.

Reads {"roots", "module" or "file", "sub", "own"} from standard input and
prints a JSON list of problems. "own" says that this is the Python of the job,
so that installed packages can be checked as well.
"""

import ast
import importlib.util
import json
import os
import sys

MAX_FILES = 400


def main():
    job = json.load(sys.stdin)
    roots = [r for r in job["roots"] if os.path.isdir(r)]
    problems, trees, names_of = [], {}, {}
    moved_path = [False]

    def short(path):
        for r in roots:
            if path.startswith(r + os.sep):
                return os.path.relpath(path, os.path.dirname(r) if os.path.basename(r) == "src" else r)
        return path

    listed, found_at = {}, {}

    def files(folder):
        """One listing per folder, because the cluster's disk answers slowly."""
        if folder not in listed:
            try:
                listed[folder] = set(os.listdir(folder))
            except OSError:  # a file, or not there
                listed[folder] = set()
        return listed[folder]

    def find(module):
        """File of a project module, "" for a folder without code, else None."""
        if module not in found_at:
            found_at[module] = None
            for r in roots:
                *above, last = module.split(".")
                folder = os.path.join(r, *above)
                if last in files(folder):
                    inside = os.path.join(folder, last)
                    if "__init__.py" in files(inside):
                        found_at[module] = os.path.join(inside, "__init__.py")
                        break
                    if last + ".py" not in files(folder) and files(inside):
                        found_at[module] = ""
                        break
                if last + ".py" in files(folder):
                    found_at[module] = os.path.join(folder, last + ".py")
                    break
        return found_at[module]

    def tree_of(path):
        if path not in trees:
            trees[path] = None
            if len(trees) > MAX_FILES:
                return None
            try:
                with open(path, "rb") as f:
                    text = f.read()
                moved_path[0] = moved_path[0] or b"sys.path" in text
                trees[path] = ast.parse(text, path)
            except SyntaxError as e:
                if job["own"]:
                    problems.append("%s:%s: %s" % (short(path), e.lineno, e.msg))
            except OSError:
                pass
        return trees[path]

    def names(path):
        """Names a module defines, or None if that cannot be known."""
        if path in names_of:
            return names_of[path]
        names_of[path] = None  # a circular import counts as unknown
        tree = tree_of(path)
        if tree is None:
            return None
        found, todo = set(), list(tree.body)
        while todo:
            n = todo.pop()
            if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
                found.add(n.name)
                continue
            if isinstance(n, ast.ImportFrom) and any(a.name == "*" for a in n.names):
                return None
            if isinstance(n, (ast.Import, ast.ImportFrom)):
                found.update((a.asname or a.name).split(".")[0] for a in n.names)
            elif isinstance(n, ast.Name) and isinstance(n.ctx, ast.Store):
                found.add(n.id)
            elif isinstance(n, ast.Name) and n.id in ("globals", "exec", "setattr"):
                return None
            elif type(n).__name__ in ("MatchAs", "MatchStar", "MatchMapping", "TypeAlias"):
                return None
            todo.extend(ast.iter_child_nodes(n))
        if "__getattr__" in found:
            return None
        names_of[path] = found
        return found

    def imports(body):
        """Imports that surely run when the module is loaded."""
        for n in body:
            if isinstance(n, (ast.Import, ast.ImportFrom)):
                yield n
            elif isinstance(n, ast.If) and "__name__" in ast.dump(n.test):
                for m in imports(n.body):
                    yield m

    seen = set()

    def visit(path, package):
        if not path or path in seen or len(problems) >= 5:
            return
        seen.add(path)
        tree = tree_of(path)
        if tree is None:
            return
        for n in imports(tree.body):
            where = "%s:%d" % (short(path), n.lineno)
            if isinstance(n, ast.Import):
                for a in n.names:
                    load(a.name, where)
                continue
            module = n.module or ""
            if n.level:
                parts = package.split(".") if package else []
                parts = parts[: len(parts) - n.level + 1]
                if not parts:
                    continue
                module = ".".join(parts + ([module] if module else []))
            target = load(module, where)
            if target is None:
                continue
            known = names(target) if target else set()
            for a in n.names:
                if a.name == "*":
                    continue
                sub = find(module + "." + a.name)
                if sub is not None and (known is None or a.name not in known):
                    load(module + "." + a.name, where)
                elif known is not None and a.name not in known and not a.name.startswith("__"):
                    problems.append("%s imports %s, which %s does not define" % (where, a.name, short(target) if target else module))

    def load(module, where):
        """Follows a module and all its parents. None if it is not ours."""
        parts = module.split(".")
        if find(parts[0]) is None:
            if job["own"] and not moved_path[0] and parts[0] not in seen:
                seen.add(parts[0])
                try:
                    missing = importlib.util.find_spec(parts[0]) is None
                except (ValueError, ImportError):
                    missing = False
                if missing:
                    problems.append("%s imports %s, which is not installed in %s" % (where, parts[0], sys.executable))
            return None
        path = None
        for i in range(1, len(parts) + 1):
            name = ".".join(parts[:i])
            path = find(name)
            if path is None:
                parent = find(".".join(parts[: i - 1]))
                if parent and names(parent) is None:
                    return None
                problems.append("%s imports %s, which does not exist" % (where, name))
                return None
            visit(path, name if path.endswith("__init__.py") else ".".join(parts[: i - 1]))
        return path

    if job.get("module"):
        module = job["module"]
        path = find(module)
        if path is None and find(module.split(".")[0]) is None:
            load(module, "the script")
        elif path is None:
            problems.append("python -m %s: there is no such module" % module)
        else:
            start = path
            if path == "" or path.endswith("__init__.py"):
                start = find(module + ".__main__")
                load(module, "the script")
                if start is None:
                    problems.append("python -m %s: the package has no __main__.py" % module)
            visit(start, module if start != path else module.rpartition(".")[0])
    else:
        roots.insert(0, os.path.dirname(os.path.abspath(job["file"])))
        visit(job["file"], "")

    # A command line such as "-m analysis decoding" often picks its module from
    # a table {"decoding": "analysis.decoding.cli"}.
    if job.get("sub") and not problems:
        for path in list(seen):
            tree = trees.get(path)
            for n in ast.walk(tree) if tree else ():
                if not isinstance(n, ast.Dict):
                    continue
                for k, v in zip(n.keys, n.values):
                    if not (isinstance(k, ast.Constant) and k.value == job["sub"]):
                        continue
                    for c in ast.walk(v):
                        if isinstance(c, ast.Constant) and isinstance(c.value, str) and find(c.value.partition(":")[0].split(".")[0] or "?") is not None and "." in c.value:
                            name = c.value.partition(":")[0]
                            if name.replace(".", "").replace("_", "").isalnum() and find(name) is not None:
                                load(name, "%s:%d" % (short(path), c.lineno))

    if moved_path[0]:  # the code changes where Python looks, so nothing is certain
        problems = [p for p in problems if " imports " not in p and "no such module" not in p]
    print(json.dumps(list(dict.fromkeys(problems))[:5]))


main()
