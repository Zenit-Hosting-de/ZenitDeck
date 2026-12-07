import { Code, ConnectError } from '@connectrpc/connect';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { provisioningError } from './provisioning-errors';

describe('provisioning errors', () => {
  it.each([
    { err: new ConnectError('x', Code.Unavailable), kind: 'offline' },
    {
      err: new ConnectError('fresh second factor required', Code.PermissionDenied),
      kind: 'freshMfa',
    },
    { err: new ConnectError('denied', Code.PermissionDenied), kind: 'forbidden' },
    { err: new ConnectError('bad', Code.InvalidArgument), kind: 'invalid' },
    {
      err: new ConnectError('the plan has expired; plan again', Code.FailedPrecondition),
      kind: 'expired',
    },
    {
      err: new ConnectError(
        'confirm_name does not match the cluster name',
        Code.FailedPrecondition,
      ),
      kind: 'confirmName',
    },
    {
      err: new ConnectError('cluster is upgrading', Code.FailedPrecondition),
      kind: 'precondition',
    },
    { err: new ConnectError('busy', Code.AlreadyExists), kind: 'conflict' },
    { err: new ConnectError('gone', Code.NotFound), kind: 'notFound' },
    { err: new ConnectError('no', Code.Unimplemented), kind: 'unsupported' },
    { err: new ConnectError('session', Code.Unauthenticated), kind: 'unauthenticated' },
    { err: new ConnectError('boom', Code.Internal), kind: 'other' },
    { err: new StepUpCanceledError(), kind: 'canceled' },
  ])('maps to $kind', ({ err, kind }) => {
    const view = provisioningError(err);
    expect(view.kind).toBe(kind);
    expect(view.message).not.toBe('');
  });

  it('keeps the panel message as detail', () => {
    expect(
      provisioningError(new ConnectError('cluster is upgrading', Code.FailedPrecondition)).detail,
    ).toBe('cluster is upgrading');
  });
});
