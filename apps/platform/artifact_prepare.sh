mkdir -p /w/src /w/dist /w/go
cd /w/src
export GIT_CONFIG_COUNT="${GIT_CONFIG_COUNT:-0}"
git init -q
git remote add origin "$REPO_URL"
git -c protocol.version=2 fetch -q --depth 1 origin "$REF"
git checkout -q FETCH_HEAD
git --no-pager log --oneline -1
