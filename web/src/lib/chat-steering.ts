export function shouldSteerOnSubmit(running: boolean, value: string): boolean {
  return running && value.trim().length > 0 && !/^\s*\/btw(?:\s|$)/.test(value);
}
