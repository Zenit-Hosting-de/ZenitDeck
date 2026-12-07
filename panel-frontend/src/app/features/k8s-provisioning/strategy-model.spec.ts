import { DEFAULT_K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import {
  defaultStrategy,
  strategyErrors,
  strategyValid,
  toStrategyInput,
  type StrategyModel,
} from './strategy-model';

const limits = DEFAULT_K8S_PROVISIONING_SETTINGS.upgrade;

describe('upgrade strategy model', () => {
  it('starts from the settings and is valid', () => {
    const m = defaultStrategy(limits);
    expect(m).toEqual({
      batchSize: String(limits.defaultBatchSize),
      maxFailures: String(limits.defaultMaxFailures),
      pauseBetweenSeconds: String(limits.defaultPauseSeconds),
      healthWaitSeconds: '0',
    });
    expect(strategyValid(strategyErrors(m, limits))).toBe(true);
  });

  it.each<{ patch: Partial<StrategyModel>; field: keyof StrategyModel }>([
    { patch: { batchSize: '0' }, field: 'batchSize' },
    { patch: { batchSize: String(limits.batchSizeMax + 1) }, field: 'batchSize' },
    { patch: { maxFailures: '-1' }, field: 'maxFailures' },
    { patch: { pauseBetweenSeconds: '1.5' }, field: 'pauseBetweenSeconds' },
    { patch: { healthWaitSeconds: 'abc' }, field: 'healthWaitSeconds' },
  ])('rejects $patch', ({ patch, field }) => {
    const errors = strategyErrors({ ...defaultStrategy(limits), ...patch }, limits);
    expect(errors[field]).toContain('ganze Zahl');
    expect(strategyValid(errors)).toBe(false);
  });

  it('converts to the request values', () => {
    expect(
      toStrategyInput({
        batchSize: ' 2',
        maxFailures: '1',
        pauseBetweenSeconds: '60',
        healthWaitSeconds: '300',
      }),
    ).toEqual({ batchSize: 2, maxFailures: 1, pauseBetweenSeconds: 60, healthWaitSeconds: 300 });
  });
});
