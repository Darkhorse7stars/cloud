: "${GIT_TOKEN:?empty build token}"
: "${FORGE_URL:?no forge origin}"
basic="Authorization: Basic $(printf 'x-access-token:%s' "$GIT_TOKEN" | base64 | tr -d '\n')"
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="http.${FORGE_URL}/.extraheader" GIT_CONFIG_VALUE_0="$basic"
if [ -n "${FORGE_AUDIENCE:-}" ] && [ "$FORGE_AUDIENCE" != "$FORGE_URL" ]; then
  export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_1="http.${FORGE_AUDIENCE}/.extraheader" GIT_CONFIG_VALUE_1="$basic"
fi
