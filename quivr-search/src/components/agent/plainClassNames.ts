// Stands in for `tailwind-merge` in the build (vite.config.ts): Streamdown
// merges Tailwind class names with it, and this app has no Tailwind, so its
// class names are only joined.
export function extendTailwindMerge() {
  return (...classes: Array<string | false | null | undefined>) => classes.filter(Boolean).join(" ");
}
export const twMerge = extendTailwindMerge();
