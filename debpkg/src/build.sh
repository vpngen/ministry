#!/bin/sh

set -e

export CGO_ENABLED=0

go build -C ministry/cmd/checkbrigadier -o ../../../bin/checkbrigadier
go build -C ministry/cmd/ckvip -o ../../../bin/ckvip
go build -C ministry/cmd/reqvipid -o ../../../bin/reqvipid
go build -C ministry/cmd/readmsgs -o ../../../bin/readmsgs
go build -C ministry/cmd/ckfree -o ../../../bin/ckfree
go build -C ministry/cmd/readpush -o ../../../bin/readpush
go build -C ministry/cmd/readpushvip -o ../../../bin/readpushvip
go build -C ministry/cmd/ckvip-push -o ../../../bin/ckvip-push
go build -C ministry/cmd/createbrigade -o ../../../bin/createbrigade
go build -C ministry/cmd/procreate -o ../../../bin/procreate
go build -C ministry/cmd/restorebrigadier -o ../../../bin/restorebrigadier
go build -C ministry/cmd/syncstats -o ../../../bin/syncstats
go build -C ministry/cmd/recodesnaps -o ../../../bin/recodesnaps
go build -C ministry/cmd/recodesnapmap -o ../../../bin/recodesnapmap
go build -C ministry/cmd/synclabels -o ../../../bin/synclabels
go build -C ministry/cmd/reservebrigade -o ../../../bin/reservebrigade
go build -C ministry/cmd/protrial -o ../../../bin/protrial
go build -C ministry/cmd/ckpro -o ../../../bin/ckpro
go build -C ministry/cmd/proctl -o ../../../bin/proctl
go build -C ministry/cmd/prokey -o ../../../bin/prokey
go build -C ministry/cmd/proreq -o ../../../bin/proreq


go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.43.1 # fix go 1.24

mkdir -p "${SHARED_BASE}/pkg"
nfpm package --config "ministry/debpkg/nfpm.yaml" --target "${SHARED_BASE}/pkg" --packager deb
nfpm package --config "ministry/debpkg/nfpm-stage.yaml" --target "${SHARED_BASE}/pkg" --packager deb

chown "${USER_UID}":"${USER_UID}" "${SHARED_BASE}/pkg/"*.deb
