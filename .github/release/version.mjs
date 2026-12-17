// A semantic-release plugin: names the release's tag to release.yml, and tags only the version the run built.
import { appendFileSync } from "node:fs";

export function verifyRelease(_config, { env, nextRelease: { gitTag } }) {
  if (env.RELEASE_TAG && env.RELEASE_TAG !== gitTag) {
    throw new Error(`this run built ${env.RELEASE_TAG}, and its commits now release ${gitTag}: nothing is tagged`);
  }
  if (env.GITHUB_OUTPUT) {
    appendFileSync(env.GITHUB_OUTPUT, `tag=${gitTag}\n`);
  }
}
