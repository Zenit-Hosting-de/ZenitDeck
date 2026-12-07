import { fromLocalInput, reasonError, toLocalInput, untilError } from './maintenance-model';
import { TEXTE } from '../../i18n/texte';

const W = TEXTE.cluster.wartung;
const NOW = new Date(2026, 11, 7, 12, 0);

describe('maintenance model', () => {
  it('round-trips local input values', () => {
    const d = new Date(2026, 11, 24, 18, 5);
    expect(toLocalInput(d)).toBe('2026-12-24T18:05');
    expect(fromLocalInput('2026-12-24T18:05')).toEqual(d);
    expect(fromLocalInput('2026-02-30T10:00')).toBeUndefined();
    expect(fromLocalInput('morgen')).toBeUndefined();
  });

  it.each([
    ['', W.endeFehlt],
    ['2026-12-07T11:00', W.endeVergangen],
    ['2027-03-01T12:00', W.endeZuWeit(30)],
    ['2026-12-07T14:00', undefined],
  ])('untilError(%j)', (value, want) => {
    expect(untilError(value, NOW, 30)).toBe(want);
  });

  it.each([
    ['  ', W.grundFehlt],
    ['Kernel', undefined],
    ['x'.repeat(11), W.grundZuLang(10)],
  ])('reasonError(%j)', (value, want) => {
    expect(reasonError(value, 10)).toBe(want);
  });
});
