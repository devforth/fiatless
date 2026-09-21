// A side-effect stylesheet import has no type. The SPA that consumes custom/
// ships Vite's client types; this package does not, and its tsconfig is
// strict, so the one import in vue-uses.ts needs the shim.
declare module "*.css";
