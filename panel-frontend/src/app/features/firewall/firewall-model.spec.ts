import {
  FirewallApplyState,
  FirewallPolicy,
  FirewallProtocol,
  FirewallWarningKind,
  FirewallWarningSeverity,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import {
  applyStateView,
  diffSummary,
  draftError,
  emptyDraft,
  firstDuplicateRule,
  formatCountdown,
  formatSeconds,
  moveRule,
  putRule,
  removeRule,
  sameDraft,
  secondsLeft,
  toApiRuleset,
  toDraft,
  toRuleRows,
  toWarningViews,
  type Draft,
} from './firewall-model';
import { testRule, testRuleset, testWarning } from './testing';

function draft(): Draft {
  return toDraft(testRuleset());
}

describe('firewall model', () => {
  it('converts a ruleset into a draft and back without loss', () => {
    const rs = testRuleset({ forwardPolicy: FirewallPolicy.DROP });
    const d = toDraft(rs);
    expect(d.inputPolicy).toBe('drop');
    expect(d.forwardPolicy).toBe('drop');
    expect(d.rules.map((r) => r.id)).toEqual(['ssh', 'web']);
    expect(d.rules[0]?.ports).toEqual([{ from: 22, to: 22 }]);
    const back = toApiRuleset(d);
    expect(back.inputPolicy).toBe(FirewallPolicy.DROP);
    expect(back.forwardPolicy).toBe(FirewallPolicy.DROP);
    expect(back.rules[0]?.ports).toEqual([expect.objectContaining({ from: 22, to: 0 })]);
    expect(back.rules[1]?.ports.map((p) => p.from)).toEqual([80, 443]);
    expect(back.rules[0]?.sources).toEqual(['192.0.2.0/24']);
  });

  it('starts from an empty, dropping draft without ruleset', () => {
    expect(toDraft(undefined)).toEqual(emptyDraft());
    expect(emptyDraft()).toEqual({ inputPolicy: 'drop', forwardPolicy: 'unchanged', rules: [] });
  });

  it('drops ports of ICMP and any rules when converting', () => {
    const d = toDraft(testRuleset({ rules: [testRule({ protocol: FirewallProtocol.ICMP })] }));
    expect(toApiRuleset(d).rules[0]?.ports).toEqual([]);
  });

  it('compares drafts by content, ignoring keys and ids', () => {
    const a = draft();
    const b = draft();
    expect(a.rules[0]?.key).not.toBe(b.rules[0]?.key);
    expect(sameDraft(a, b)).toBe(true);
    expect(sameDraft(a, { ...b, inputPolicy: 'accept' })).toBe(false);
    expect(sameDraft(a, moveRule(b, 0, 1))).toBe(false);
  });

  it.each([
    { index: 0, delta: 1, ids: ['web', 'ssh'] },
    { index: 1, delta: -1, ids: ['web', 'ssh'] },
    { index: 0, delta: -1, ids: ['ssh', 'web'] },
    { index: 1, delta: 1, ids: ['ssh', 'web'] },
    { index: 5, delta: 1, ids: ['ssh', 'web'] },
  ])('moveRule($index, $delta)', ({ index, delta, ids }) => {
    expect(moveRule(draft(), index, delta).rules.map((r) => r.id)).toEqual(ids);
  });

  it('puts, appends and removes rules', () => {
    const d = draft();
    const extra = { ...(d.rules[0] as Draft['rules'][number]), key: 'x', id: '', comment: 'extra' };
    expect(putRule(d, -1, extra).rules.map((r) => r.comment)).toEqual([
      'SSH admin',
      'Web',
      'extra',
    ]);
    expect(putRule(d, 1, extra).rules.map((r) => r.comment)).toEqual(['SSH admin', 'extra']);
    expect(removeRule(d, 0).rules.map((r) => r.id)).toEqual(['web']);
  });

  it('finds duplicate rules and too many rules', () => {
    const d = draft();
    const dup = {
      ...d,
      rules: [...d.rules, { ...(d.rules[0] as Draft['rules'][number]), key: 'k', id: '' }],
    };
    expect(firstDuplicateRule(dup.rules)).toEqual([1, 3]);
    expect(draftError(dup, 10)).toContain('Regel 3 entspricht Regel 1');
    expect(draftError(d, 1)).toContain('Höchstens 1 Regeln');
    expect(draftError(d, 10)).toBeUndefined();
  });

  it('formats rows for the table', () => {
    const rows = toRuleRows(
      toDraft(
        testRuleset({
          rules: [
            testRule(),
            testRule({
              id: 'any',
              protocol: FirewallProtocol.ANY,
              ports: [],
              sources: [],
              interface: 'eth0',
              log: true,
            }),
          ],
        }),
      ).rules,
    );
    expect(rows[0]).toEqual(
      expect.objectContaining({
        number: 1,
        direction: 'Eingehend',
        action: 'Erlauben',
        actionStatus: 'success',
        protocol: 'TCP',
        ports: '22',
        sources: '192.0.2.0/24',
        destinations: 'beliebig',
        comment: 'SSH admin',
      }),
    );
    expect(rows[1]).toEqual(
      expect.objectContaining({
        ports: '–',
        sources: 'beliebig',
        extra: 'über eth0, protokolliert',
      }),
    );
  });

  it('translates warnings and puts lockout warnings first', () => {
    const views = toWarningViews([
      testWarning({
        code: 'kubernetes_restricted',
        kind: FirewallWarningKind.KUBERNETES,
        severity: FirewallWarningSeverity.RESTRICTED,
        port: 6443,
        ruleIndex: 2,
      }),
      testWarning(),
      testWarning({ code: 'unknown_code', message: 'raw message', port: 0 }),
    ]);
    expect(views.map((v) => v.lockout)).toEqual([true, true, false]);
    expect(views[0]).toEqual({
      text: 'SSH wird für alle Adressen blockiert.',
      source: 'Standard-Richtlinie',
      port: '22/tcp',
      lockout: true,
    });
    expect(views[1]?.text).toBe('raw message');
    expect(views[2]).toEqual(expect.objectContaining({ source: 'Regel 3', port: '6443/tcp' }));
  });

  it.each([
    { diff: undefined, want: '' },
    { diff: { added: [], removed: [], unchanged: true }, want: '' },
    {
      diff: {
        added: [testRule()],
        removed: [testRule(), testRule()],
        inputPolicyChanged: true,
        reordered: true,
      },
      want: '1 Regel kommt hinzu, 2 Regeln fallen weg, Eingehende Richtlinie ändert sich, Reihenfolge ändert sich',
    },
  ])('summarizes a diff', ({ diff, want }) => {
    expect(diffSummary(diff as never)).toBe(want);
  });

  it.each([
    { state: FirewallApplyState.PLANNED, text: 'Geplant', badge: 'info', final: false },
    {
      state: FirewallApplyState.APPLIED,
      text: 'Wartet auf Bestätigung',
      badge: 'warning',
      final: false,
    },
    { state: FirewallApplyState.CONFIRMED, text: 'Bestätigt', badge: 'success', final: true },
    { state: FirewallApplyState.ROLLED_BACK, text: 'Zurückgerollt', badge: 'warning', final: true },
    { state: FirewallApplyState.FAILED, text: 'Fehlgeschlagen', badge: 'danger', final: true },
    { state: FirewallApplyState.UNSPECIFIED, text: 'Unbekannt', badge: 'neutral', final: false },
  ])('apply state $text', ({ state, text, badge, final }) => {
    expect(applyStateView(state)).toEqual(expect.objectContaining({ text, badge, final }));
  });

  it('counts down and formats', () => {
    const now = new Date('2026-12-07T12:00:00Z');
    expect(secondsLeft(new Date('2026-12-07T12:01:05Z'), now)).toBe(65);
    expect(secondsLeft(new Date('2026-12-07T11:59:00Z'), now)).toBe(0);
    expect(formatCountdown(65)).toBe('1:05');
    expect(formatCountdown(9)).toBe('0:09');
    expect(formatCountdown(0)).toBe('0:00');
    expect(formatCountdown(-5)).toBe('0:00');
    expect(formatSeconds(30)).toBe('30 Sekunden');
    expect(formatSeconds(60)).toBe('1 Minute');
    expect(formatSeconds(300)).toBe('5 Minuten');
    expect(formatSeconds(90)).toBe('90 Sekunden');
  });

  it('handles accept/unspecified policies, drop/reject/empty-port rows, PANEL lockout, and forwardPolicyChanged', () => {
    const d = toDraft(
      testRuleset({
        inputPolicy: FirewallPolicy.ACCEPT,
        forwardPolicy: FirewallPolicy.ACCEPT,
        rules: [
          testRule({ id: 'r1', direction: 0, action: 0, protocol: 0, ports: [] }),
          testRule({ id: 'r2', action: 2, ports: [] }),
          testRule({ id: 'r3', action: 3, ports: [{ from: 8000, to: 8010 }] }),
        ],
      }),
    );
    expect(d.inputPolicy).toBe('accept');
    expect(d.forwardPolicy).toBe('accept');
    expect(d.rules[0]).toEqual(
      expect.objectContaining({ direction: 'in', action: 'accept', protocol: 'any' }),
    );
    expect(sameDraft(d, { ...d, forwardPolicy: 'unchanged' })).toBe(false);
    expect(sameDraft(d, { ...d, rules: d.rules.map((r, i) => (i === 0 ? { ...r, log: true } : r)) })).toBe(
      false,
    );
    expect(sameDraft(d, { ...d, rules: d.rules.map((r, i) => (i === 0 ? { ...r, iface: 'eth1' } : r)) })).toBe(
      false,
    );

    const rows = toRuleRows(d.rules);
    expect(rows[0]?.ports).toBe('–');
    expect(rows[1]).toEqual(expect.objectContaining({ actionStatus: 'danger', ports: 'alle' }));
    expect(rows[2]).toEqual(expect.objectContaining({ actionStatus: 'warning', ports: '8000-8010' }));

    const [panelWarn] = toWarningViews([
      testWarning({
        code: 'panel_restricted',
        kind: FirewallWarningKind.PANEL,
        severity: FirewallWarningSeverity.RESTRICTED,
      }),
    ]);
    expect(panelWarn?.lockout).toBe(true);
    expect(diffSummary({ forwardPolicyChanged: true, added: [], removed: [] } as never)).toBe(
      'Weiterleitungs-Richtlinie ändert sich',
    );
    expect(applyStateView(99 as FirewallApplyState)).toEqual(
      expect.objectContaining({ key: 'unknown', badge: 'neutral', final: false }),
    );
  });
});
