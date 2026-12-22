module.exports = {
  "branches": ["main"],
  "tagFormat": "v${version}",
  "plugins": [
    process.env.ELIDA_1_0_TREE
      ? "./scripts/first-stable.mjs"
      : "@semantic-release/commit-analyzer",
    "@semantic-release/release-notes-generator",
    "@semantic-release/github"
  ]
};
