/** Maximum accepted length for regex patterns checked by {@link isSafePattern}. */
export const MAX_PATTERN_LENGTH = 256;

/** Maximum number of unbounded quantifiers (`*`, `+`, `{m,}`) allowed in one alternative branch. */
const MAX_UNBOUNDED_QUANTIFIERS = 2;

/** Maximum product of bounded variable quantifier spans in a single branch with 2+ variable quantifiers. */
const MAX_BOUNDED_COMBINATIONS = 65_536;

interface GroupState {
  hasVariableQuantifier: boolean;
  hasAlternation: boolean;
  isLookaround: boolean;
  hasAtom: boolean;
  startsWithVariable: boolean;
  endsWithVariable: boolean;
  unboundedCount: number;
  variableCount: number;
  boundedCombinations: number;
  anyBranchHasAtom: boolean;
  anyBranchEmpty: boolean;
  anyBranchStartsWithVariable: boolean;
  anyBranchEndsWithVariable: boolean;
  maxUnboundedCount: number;
  maxVariableCount: number;
  maxBoundedCombinations: number;
}

interface QuantifierInfo {
  variable: boolean;
  repeating: boolean;
  unbounded: boolean;
  zeroLength: boolean;
  boundedSpan: number;
  end: number;
}

function createGroupState(isLookaround: boolean): GroupState {
  return {
    hasVariableQuantifier: false,
    hasAlternation: false,
    isLookaround,
    hasAtom: false,
    startsWithVariable: false,
    endsWithVariable: false,
    unboundedCount: 0,
    variableCount: 0,
    boundedCombinations: 1,
    anyBranchHasAtom: false,
    anyBranchEmpty: false,
    anyBranchStartsWithVariable: false,
    anyBranchEndsWithVariable: false,
    maxUnboundedCount: 0,
    maxVariableCount: 0,
    maxBoundedCombinations: 1,
  };
}

function multiplyCapped(a: number, b: number): number {
  const limit = MAX_BOUNDED_COMBINATIONS + 1;
  if (a >= limit || b >= limit) {
    return limit;
  }
  const product = a * b;
  return product > limit ? limit : product;
}

function commitBranch(group: GroupState, isAlternation: boolean): void {
  if (isAlternation) {
    group.hasAlternation = true;
  }
  if (group.hasAtom) {
    group.anyBranchHasAtom = true;
  } else {
    group.anyBranchEmpty = true;
  }
  if (group.startsWithVariable) {
    group.anyBranchStartsWithVariable = true;
  }
  if (group.endsWithVariable) {
    group.anyBranchEndsWithVariable = true;
  }
  if (group.unboundedCount > group.maxUnboundedCount) {
    group.maxUnboundedCount = group.unboundedCount;
  }
  if (group.variableCount > group.maxVariableCount) {
    group.maxVariableCount = group.variableCount;
  }
  if (group.boundedCombinations > group.maxBoundedCombinations) {
    group.maxBoundedCombinations = group.boundedCombinations;
  }
  group.hasAtom = false;
  group.startsWithVariable = false;
  group.endsWithVariable = false;
  group.unboundedCount = 0;
  group.variableCount = 0;
  group.boundedCombinations = 1;
}

function applyQuantifierMetrics(group: GroupState, q: QuantifierInfo): boolean {
  if (q.variable) {
    group.hasVariableQuantifier = true;
    group.variableCount++;
  }
  if (q.unbounded) {
    group.unboundedCount++;
    if (group.unboundedCount > MAX_UNBOUNDED_QUANTIFIERS) {
      return false;
    }
  } else if (q.variable) {
    group.boundedCombinations = multiplyCapped(group.boundedCombinations, q.boundedSpan);
  }
  return !(group.variableCount >= 2 && group.boundedCombinations > MAX_BOUNDED_COMBINATIONS);
}

function applyAtom(group: GroupState, q: QuantifierInfo | undefined): boolean {
  if (q?.zeroLength) {
    return true;
  }
  if (q?.variable) {
    if (group.endsWithVariable) {
      return false;
    }
    if (!group.hasAtom) {
      group.startsWithVariable = true;
    }
    group.hasAtom = true;
    group.endsWithVariable = true;
    return applyQuantifierMetrics(group, q);
  }
  group.hasAtom = true;
  group.endsWithVariable = false;
  return true;
}

function readQuantifier(pattern: string, index: number): QuantifierInfo | undefined {
  const ch = pattern[index];
  if (ch === '+' || ch === '*') {
    const lazy = pattern[index + 1] === '?' ? 1 : 0;
    return {
      variable: true,
      repeating: true,
      unbounded: true,
      zeroLength: false,
      boundedSpan: 1,
      end: index + lazy,
    };
  }
  if (ch === '?') {
    const lazy = pattern[index + 1] === '?' ? 1 : 0;
    return {
      variable: true,
      repeating: false,
      unbounded: false,
      zeroLength: false,
      boundedSpan: 2,
      end: index + lazy,
    };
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
      unbounded: max === Infinity,
      zeroLength: max === 0,
      boundedSpan: max !== min && max !== Infinity ? Math.max(1, max - min + 1) : 1,
      end,
    };
  }
  return undefined;
}

/**
 * Checks whether a regex source string is safe to compile and run with
 * JavaScript's backtracking RegExp engine. Rejects patterns longer than 256
 * characters, backreferences, unbalanced groups/classes, repeated groups
 * that contain variable quantifiers or alternation (e.g. `(a+)+`, `(a|aa)+`),
 * single alternatives with 3+ unbounded quantifiers, adjacent variable
 * quantifiers (including across non-consuming wrappers/anchors/lookarounds),
 * and multi-variable alternatives with excessive bounded branching.
 */
export function isSafePattern(pattern: string): boolean {
  if (pattern.length > MAX_PATTERN_LENGTH) {
    return false;
  }
  const stack: GroupState[] = [createGroupState(false)];
  let inClass = false;
  for (let i = 0; i < pattern.length; i++) {
    const ch = pattern[i];
    if (ch === '\\') {
      const next = pattern[++i];
      if (!inClass && next !== undefined && ((next >= '1' && next <= '9') || next === 'k')) {
        return false;
      }
      if (!inClass && next !== undefined && next !== 'b' && next !== 'B') {
        const q = readQuantifier(pattern, i + 1);
        if (!applyAtom(stack[stack.length - 1], q)) {
          return false;
        }
        if (q) {
          i = q.end;
        }
      }
      continue;
    }
    if (inClass) {
      if (ch === ']') {
        inClass = false;
        const q = readQuantifier(pattern, i + 1);
        if (!applyAtom(stack[stack.length - 1], q)) {
          return false;
        }
        if (q) {
          i = q.end;
        }
      }
      continue;
    }
    if (ch === '[') {
      inClass = true;
      continue;
    }
    if (ch === '^' || ch === '$') {
      continue;
    }
    if (ch === '(') {
      let isLookaround = false;
      if (pattern[i + 1] === '?') {
        if (pattern[i + 2] === ':') {
          i += 2;
        } else if (pattern[i + 2] === '=' || pattern[i + 2] === '!') {
          isLookaround = true;
          i += 2;
        } else if (
          pattern[i + 2] === '<' &&
          (pattern[i + 3] === '=' || pattern[i + 3] === '!')
        ) {
          isLookaround = true;
          i += 3;
        } else if (pattern[i + 2] === '<') {
          const close = pattern.indexOf('>', i + 3);
          if (close === -1) {
            return false;
          }
          i = close;
        }
      }
      stack.push(createGroupState(isLookaround));
      continue;
    }
    if (ch === '|') {
      commitBranch(stack[stack.length - 1], true);
      continue;
    }
    if (ch === ')') {
      if (stack.length === 1) {
        return false;
      }
      const group = stack.pop()!;
      commitBranch(group, false);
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
      if (group.isLookaround || q?.zeroLength) {
        continue;
      }
      const startsWithVariable =
        group.anyBranchStartsWithVariable || Boolean(q?.variable && q.repeating);
      if (parent.endsWithVariable && startsWithVariable) {
        return false;
      }
      if (!parent.hasAtom && startsWithVariable) {
        parent.startsWithVariable = true;
      }
      if (group.anyBranchHasAtom) {
        parent.hasAtom = true;
      }
      parent.unboundedCount += group.maxUnboundedCount;
      parent.variableCount += group.maxVariableCount;
      parent.boundedCombinations = multiplyCapped(
        parent.boundedCombinations,
        group.maxBoundedCombinations,
      );
      if (parent.unboundedCount > MAX_UNBOUNDED_QUANTIFIERS) {
        return false;
      }
      if (q && !applyQuantifierMetrics(parent, q)) {
        return false;
      }
      if (parent.variableCount >= 2 && parent.boundedCombinations > MAX_BOUNDED_COMBINATIONS) {
        return false;
      }
      if (group.anyBranchHasAtom) {
        parent.endsWithVariable =
          group.anyBranchEndsWithVariable || group.anyBranchEmpty || Boolean(q?.variable);
      } else if (q?.variable) {
        parent.endsWithVariable = true;
      }
      continue;
    }
    const standalone = readQuantifier(pattern, i);
    if (standalone) {
      if (!applyAtom(stack[stack.length - 1], standalone)) {
        return false;
      }
      i = standalone.end;
      continue;
    }
    const q = readQuantifier(pattern, i + 1);
    if (!applyAtom(stack[stack.length - 1], q)) {
      return false;
    }
    if (q) {
      i = q.end;
    }
  }
  return stack.length === 1 && !inClass;
}
