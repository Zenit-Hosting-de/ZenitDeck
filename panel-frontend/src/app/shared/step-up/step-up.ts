import { Injectable, inject } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { isFreshMfaRequired } from '../../core/api/errors';
import { StepUpDialog } from './step-up-dialog';

/** Thrown by {@link StepUp.run} when the user closed the TOTP prompt without verifying. */
export class StepUpCanceledError extends Error {
  constructor() {
    super('step-up canceled');
    this.name = 'StepUpCanceledError';
  }
}

/**
 * Runs an API call that may need a fresh second factor (DeleteServer and
 * other dangerous actions, SECURITY 4.5/4.6). When the panel answers
 * `PermissionDenied` "fresh second factor required", the step-up dialog asks
 * for the TOTP code; after a successful verification the call is repeated
 * exactly once. Every other error, including one of the repeated call, is
 * passed on unchanged. Closing the dialog rejects with
 * {@link StepUpCanceledError} without repeating the call.
 */
@Injectable({ providedIn: 'root' })
export class StepUp {
  private readonly dialog = inject(ZDialog);

  async run<T>(action: () => Promise<T>): Promise<T> {
    try {
      return await action();
    } catch (err) {
      if (!isFreshMfaRequired(err)) {
        throw err;
      }
    }
    const ref = this.dialog.open<boolean>(StepUpDialog);
    const verified = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (verified !== true) {
      throw new StepUpCanceledError();
    }
    return action();
  }
}
