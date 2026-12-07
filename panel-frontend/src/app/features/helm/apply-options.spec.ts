import { defaultApplyOptions, toApplyOptions } from './apply-options';

describe('apply options', () => {
  it.each([
    {
      settings: {
        defaultWait: true,
        defaultAtomic: false,
        defaultTimeoutSeconds: 0,
        timeoutMaxSeconds: 3600,
      },
      expected: { wait: true, atomic: false, timeout: '' },
    },
    {
      settings: {
        defaultWait: false,
        defaultAtomic: true,
        defaultTimeoutSeconds: 300,
        timeoutMaxSeconds: 3600,
      },
      expected: { wait: false, atomic: true, timeout: '300' },
    },
  ])('defaults from $settings', ({ settings, expected }) => {
    expect(defaultApplyOptions(settings)).toEqual(expected);
  });

  it.each([
    {
      m: { wait: false, atomic: false, timeout: '' },
      expected: { wait: false, atomic: false, timeoutSeconds: 0 },
    },
    // Atomic implies waiting.
    {
      m: { wait: false, atomic: true, timeout: '60' },
      expected: { wait: true, atomic: true, timeoutSeconds: 60 },
    },
    { m: { wait: true, atomic: false, timeout: '9999' }, expected: undefined },
    { m: { wait: true, atomic: false, timeout: 'abc' }, expected: undefined },
  ])('converts $m', ({ m, expected }) => {
    expect(toApplyOptions(m, 3600)).toEqual(expected);
  });
});
