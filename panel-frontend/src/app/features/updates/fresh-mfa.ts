/**
 * Former name of the shared fresh-second-factor flow. The flow lives in
 * `shared/step-up/step-up.ts` ({@link StepUp}); these aliases keep older
 * imports working and resolve to the very same class, so `instanceof` checks
 * and test doubles behave identically. New code imports from `shared/step-up`.
 */
export {
  StepUp as FreshMfa,
  StepUpCanceledError as FreshMfaCanceledError,
} from '../../shared/step-up/step-up';
