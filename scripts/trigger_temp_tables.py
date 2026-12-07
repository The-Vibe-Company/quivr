"""Guard static CREATE TEMP TABLE statements in PostgreSQL trigger functions."""
import pathlib
import sys

from pglast import Error, ast, parse_sql, scan


def function_declarations(sql):
    # Deployment scripts can contain psql commands and variable references.
    # Parse only CREATE FUNCTION statements with string bodies, which the
    # scanner treats as single tokens even when they contain semicolons.
    tokens = [token for token in scan(sql) if token.name not in ('SQL_COMMENT', 'C_COMMENT')]
    names = [token.name for token in tokens]
    sql_bytes = sql.encode('utf-8')
    for index, name in enumerate(names):
        if name != 'CREATE' or (names[index + 1:index + 2] != ['FUNCTION']
                                and names[index + 1:index + 4] != ['OR', 'REPLACE', 'FUNCTION']):
            continue
        end = next((position for position in range(index + 1, len(tokens))
                    if names[position] in ('ASCII_59', 'ASCII_92')), len(tokens))
        if not any(names[pos] == 'AS' and names[pos + 1] in ('SCONST', 'USCONST')
                   for pos in range(index + 1, end - 1)):
            continue
        # The Python scanner converts PostgreSQL's byte offsets to character
        # indices. Translate back before slicing the UTF-8 source bytes.
        start = tokens[index].start
        stop = tokens[end].start if end < len(tokens) else len(sql)
        if len(sql_bytes) != len(sql):
            start = len(sql[:start].encode('utf-8'))
            stop = len(sql[:stop].encode('utf-8'))
        yield parse_sql(sql_bytes[start:stop].decode('utf-8'))[0].stmt


def creates_temp_table(body):
    # Use PostgreSQL's scanner so comments can separate keywords and quoted
    # strings and identifiers cannot masquerade as executable DDL.
    tokens = [token.name for token in scan(body) if token.name not in ('SQL_COMMENT', 'C_COMMENT')]
    for index, token in enumerate(tokens):
        if token != 'CREATE':
            continue
        start = index + 1
        if tokens[start:start + 1] in (['LOCAL'], ['GLOBAL']):
            start += 1
        if tokens[start:start + 2] in (['TEMP', 'TABLE'], ['TEMPORARY', 'TABLE']):
            return True
    return False


def check(root):
    errors = []
    for pattern in ('migrations/*.sql', 'scripts/*.sql'):
        for path in sorted(root.glob(pattern)):
            relative = path.relative_to(root)
            try:
                for function in function_declarations(path.read_text(encoding='utf-8')):
                    if (not isinstance(function, ast.CreateFunctionStmt)
                            or function.returnType is None
                            or function.returnType.names[-1].sval not in {'trigger', 'event_trigger'}):
                        continue
                    for option in function.options or ():
                        if option.defname == 'as' and len(option.arg) == 1 and creates_temp_table(option.arg[0].sval):
                            name = '.'.join(part.sval for part in function.funcname)
                            errors.append(f'{relative}: trigger function {name} creates a temporary table. '
                                          'Use transition tables or permanent staging for writers under REVOKE TEMP.')
            except Error as error:
                errors.append(f'{relative}: could not scan trigger SQL: {error}')
    return errors


if __name__ == '__main__':
    problems = check(pathlib.Path(__file__).resolve().parent.parent)
    for problem in problems:
        print(problem, file=sys.stderr)
    sys.exit(1 if problems else 0)
