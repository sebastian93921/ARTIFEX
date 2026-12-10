export function shouldSteerOnSubmit(running: boolean, value: string): boolean {
  return running && value.trim().length > 0 && !/^\s*\/btw(?:\s|$)/.test(value);
}

// A failed steering request puts the draft back only when the user has not typed
// anything new since; text typed while the request was in flight always wins.
export function restoreSteeringDraft(current: string, draft: string): string {
  return current.trim().length > 0 ? current : draft;
}
