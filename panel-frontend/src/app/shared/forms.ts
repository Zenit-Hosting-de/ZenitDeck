/** The part of a Signal Forms field state the error helper needs. */
export interface ErrorSource {
  touched(): boolean;
  errors(): readonly { message?: string }[];
}

/**
 * First error message of a field once the user has left it or the form was
 * submitted (submit touches every field). Empty keeps the hint of `z-field`.
 */
export function fieldError(state: ErrorSource): string {
  return state.touched() ? (state.errors()[0]?.message ?? '') : '';
}
