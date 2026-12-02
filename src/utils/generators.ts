const digits = "0123456789";
const tokenAlphabet =
  "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789";

const randomCredential = (alphabet: string, length: number): string => {
  if (!Number.isInteger(length) || length < 1 || length > 1024) throw new RangeError("Invalid credential length");
  const crypto = globalThis.crypto;
  if (!crypto?.getRandomValues) throw new Error("Secure random numbers are unavailable");
  const limit = 256 - (256 % alphabet.length);
  const bytes = new Uint8Array(32);
  let result = "";
  while (result.length < length) {
    crypto.getRandomValues(bytes);
    for (const value of bytes) {
      if (value < limit) result += alphabet[value % alphabet.length];
      if (result.length === length) break;
    }
  }
  return result;
};

export const generateAccessCode = (length = 5): string => randomCredential(digits, length);
export const generateToken = (length = 12): string => randomCredential(tokenAlphabet, length);

export const hoursToMilliseconds = (hours: number): number =>
  Math.round(hours * 60 * 60 * 1000);

export const formatBytes = (size: number): string => {
  if (!Number.isFinite(size) || size <= 0) {
    return "0 B";
  }

  const base = 1024;
  const units = ["B", "KB", "MB", "GB"];
  const exponent = Math.min(
    Math.floor(Math.log(size) / Math.log(base)),
    units.length - 1
  );
  const value = size / Math.pow(base, exponent);

  return `${value.toFixed(exponent === 0 ? 0 : 1)} ${units[exponent]}`;
};
