import { silenceEnd } from './silence-dialog';

const NOW = new Date('2026-12-07T12:00:00Z');

describe('silenceEnd', () => {
  it.each([
    ['preset', { duration: '3600', until: '' }, new Date('2026-12-07T13:00:00Z')],
    ['custom missing', { duration: 'custom', until: '' }, 'missing'],
    ['custom garbage', { duration: 'custom', until: 'morgen' }, 'missing'],
    ['custom past', { duration: 'custom', until: '2026-12-01T10:00' }, 'past'],
    ['custom too far', { duration: 'custom', until: '2027-06-01T10:00' }, 'tooFar'],
  ])('%s', (_name, model, expected) => {
    expect(silenceEnd(model, NOW, 30)).toEqual(expected);
  });

  it('accepts a custom time within the limit', () => {
    const end = silenceEnd({ duration: 'custom', until: '2026-12-09T10:00' }, NOW, 30);
    expect(end).toBeInstanceOf(Date);
  });
});
