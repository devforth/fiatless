// vue-tsc on TypeScript 6's compiler (the typescript6 alias): the console's typescript is 7, whose native compiler vue-tsc
// cannot extend.
require("vue-tsc").run(require.resolve("typescript6/lib/tsc.js"));
