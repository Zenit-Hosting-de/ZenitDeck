import { isSafePattern, MAX_PATTERN_LENGTH } from './safe-regex';

describe('isSafePattern', () => {
  it.each([
    '',
    '[a-z]+',
    '[0-9a-fA-F:.]+(/[0-9]{1,3})?',
    '[A-Za-z0-9.:-]+',
    '[a-z_][a-z0-9_-]{0,31}',
    '^[A-Za-z0-9][A-Za-z0-9-]{0,14}$',
    '^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){31}$',
    '^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$',
    '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$',
    '\\\\1',
    '(?:foo|bar)',
    '([a-z]+)?',
    '(?:a+){1}',
    '(?:a|b){0,1}',
    '(a{2}){3}',
    '(a+?)??',
    '(?<name>[a-z]{1,4})',
    '(?=foo)[a-z]+',
    '(?!bar)[a-z]+',
    '(?<=prefix)[0-9]+',
    '(?<!prefix)[0-9]+',
    '[a\\]b\\1\\k(c|d)+]+',
    'a{not-a-quantifier}',
    '(a{not-a-quantifier})+',
    'a'.repeat(MAX_PATTERN_LENGTH),
  ])('accepts safe pattern %s', (pattern) => {
    expect(isSafePattern(pattern)).toBe(true);
  });

  it.each([
    '(a+)+',
    '(a+)+$',
    '(a*)*',
    '(a+)*',
    '([a-z]+)*',
    '([a-zA-Z]+)*$',
    '(a{1,5})+',
    '(?:a+){2,}',
    '(?:a+){2,}?',
    '((a+)b)+',
    '(a+?)+',
    '(a|aa)+',
    '(a|aa)+?',
    '(.*a){20}',
    '((?:a|aa))+',
    '(?:a?)+',
    '((?:a{1,2}))+',
    '(?<name>a+)+',
    '(a)\\1+',
    '\\9',
    '(?<a>x)\\k<a>',
    'a)|(?:b',
    '(unclosed',
    '[unclosed',
    '[escaped\\]',
    '(?<unclosed',
    'a'.repeat(MAX_PATTERN_LENGTH + 1),
  ])('rejects unsafe or malformed pattern %s', (pattern) => {
    expect(isSafePattern(pattern)).toBe(false);
  });

  it('propagates alternation and variable quantifier flags from nested groups', () => {
    expect(isSafePattern('((a|b))+')).toBe(false);
    expect(isSafePattern('((a{2,3}))*')).toBe(false);
    expect(isSafePattern('((a|b))?')).toBe(true);
  });
});
