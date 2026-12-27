/** Maximum accepted length for regex patterns checked by {@link isSafePattern}. */
export const MAX_PATTERN_LENGTH = 256;

interface GroupState {
  hasVariableQuantifier: boolean;
  hasAlternation: boolean;
}

interface QuantifierInfo {
  variable: boolean;
  repeating: boolean;
  end: number;
}

function readQuantifier(pattern: string, index: number): QuantifierInfo | undefined {
  const ch = pattern[index];
  if (ch === '+' || ch === '*') {
    const lazy = pattern[index + 1] === '?' ? 1 : 0;
    return { variable: true, repeating: true, end: index + lazy };
  }
  if (ch === '?') {
    const lazy = pattern[index + 1] === '?' ? 1 : 0;
    return { variable: true, repeating: false, end: index + lazy };
  }
  if (ch === '{') {
    const m = /^\{(\d+)(?:,(\d*))?\}/.exec(pattern.slice(index));
    if (!m) {
      return undefined;
    }
    const min = Number(m[1]);
    const hasComma = m[0].includes(',');
    const max = hasComma ? (m[2] === '' ? Infinity : Number(m[2])) : min;
    let end = index + m[0].length - 1;
    if (pattern[end + 1] === '?') {
      end++;
    }
    return {
      variable: max !== min,
      repeating: max > 1,
      end,
    };
  }
  return undefined;
}

/**
 * Checks whether a regex source string is safe to compile and run with
 * JavaScript's backtracking RegExp engine. Rejects patterns longer than 256
 * characters, backreferences, unbalanced groups/classes, and repeated groups
 * that contain variable quantifiers or alternation (e.g. `(a+)+`, `(a|aa)+`).
 */
export function isSafePattern(pattern: string): boolean {
  if (pattern.length > MAX_PATTERN_LENGTH) {
    return false;
  }
  const stack: GroupState[] = [{ hasVariableQuantifier: false, hasAlternation: false }];
  let inClass = false;
  for (let i = 0; i < pattern.length; i++) {
    const ch = pattern[i];
    if (ch === '\\') {
      const next = pattern[++i];
      if (!inClass && next !== undefined && ((next >= '1' && next <= '9') || next === 'k')) {
        return false;
      }
      continue;
    }
    if (inClass) {
      if (ch === ']') {
        inClass = false;
      }
      continue;
    }
    if (ch === '[') {
      inClass = true;
      continue;
    }
    if (ch === '(') {
      stack.push({ hasVariableQuantifier: false, hasAlternation: false });
      if (pattern[i + 1] === '?') {
        if (pattern[i + 2] === ':' || pattern[i + 2] === '=' || pattern[i + 2] === '!') {
          i += 2;
        } else if (
          pattern[i + 2] === '<' &&
          (pattern[i + 3] === '=' || pattern[i + 3] === '!')
        ) {
          i += 3;
        } else if (pattern[i + 2] === '<') {
          const close = pattern.indexOf('>', i + 3);
          if (close === -1) {
            return false;
          }
          i = close;
        }
      }
      continue;
    }
    if (ch === '|') {
      stack[stack.length - 1].hasAlternation = true;
      continue;
    }
    if (ch === ')') {
      if (stack.length === 1) {
        return false;
      }
      const group = stack.pop()!;
      const q = readQuantifier(pattern, i + 1);
      const parent = stack[stack.length - 1];
      if (q) {
        if (q.repeating && (group.hasVariableQuantifier || group.hasAlternation)) {
          return false;
        }
        if (q.variable) {
          parent.hasVariableQuantifier = true;
        }
        i = q.end;
      }
      if (group.hasVariableQuantifier) {
        parent.hasVariableQuantifier = true;
      }
      if (group.hasAlternation) {
        parent.hasAlternation = true;
      }
      continue;
    }
    const q = readQuantifier(pattern, i);
    if (q) {
      if (q.variable) {
        stack[stack.length - 1].hasVariableQuantifier = true;
      }
      i = q.end;
    }
  }
  return stack.length === 1 && !inClass;
}
