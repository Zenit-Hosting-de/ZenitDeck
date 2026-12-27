import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { TotpDialog } from './totp-dialog';

describe('TotpDialog', () => {
  it('re-exports StepUpDialog', () => {
    expect(TotpDialog).toBe(StepUpDialog);
  });
});
