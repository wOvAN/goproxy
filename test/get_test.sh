#!/usr/bin/env bash
set -e

export GO111MODULE=on
export GOPROXY='http://127.0.0.1:8081'
export GOPATH=/tmp/go

datafile='test/testdata/get.txt'

ready=0
for _ in {1..100}; do
	if curl -fsS http://127.0.0.1:8081/healthz >/dev/null 2>&1; then
		ready=1
		break
	fi
	sleep 0.1
done
if (( ! ready )); then
	printf 'proxy is not ready on 127.0.0.1:8081\n' >&2
	exit 1
fi

while read -r line; do
	go get -v ${line}
done < "${datafile}"