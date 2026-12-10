import { defineConfig, globalIgnores } from "eslint/config";
import { builtinRules } from "eslint/use-at-your-own-risk";
import pluginVue from "eslint-plugin-vue";
import tseslint from "typescript-eslint";

// ESLint's recommended core rules, the set @eslint/js publishes, read from the rules themselves.
const recommended = Object.fromEntries(
  [...builtinRules].filter(([, rule]) => rule.meta?.docs?.recommended).map(([name]) => [name, "error"]),
);

export default defineConfig([
  globalIgnores([".adminforth/", ".spa/"]),
  { rules: recommended },
  tseslint.configs.recommended,
  pluginVue.configs["flat/essential"],
  {
    files: ["**/*.vue"],
    languageOptions: { parserOptions: { parser: tseslint.parser } },
  },
  {
    rules: {
      // TypeScript and vue-tsc check names, browser and Node globals included.
      "no-undef": "off",
      // A startup refusal names the setting in its own words; the driver's error can carry connection details.
      "preserve-caught-error": "off",
      // Vendor objects are any at the AdminForth boundary, a known debt (operate/architecture/known-debts).
      "@typescript-eslint/no-explicit-any": "off",
      "@typescript-eslint/no-unused-vars": [
        "error",
        { argsIgnorePattern: "^_", varsIgnorePattern: "^_", destructuredArrayIgnorePattern: "^_" },
      ],
      // A test re-destructures some of one fixture's parts and keeps the rest.
      "prefer-const": ["error", { destructuring: "all" }],
      // AdminForth loads each component by its file; none is registered as an element.
      "vue/multi-word-component-names": "off",
    },
  },
  // The stand-ins carry the names of the vendor components they replace.
  { files: ["custom/standin/**"], rules: { "vue/no-reserved-component-names": "off" } },
]);
