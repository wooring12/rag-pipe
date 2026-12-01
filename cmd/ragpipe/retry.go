package main

import (
	"net/http"
	"strconv"
)

// cmdRetry 는 실패한 문서를 다시 처리하게 한다: 문서 번호 하나, 또는 --all 로 실패 문서 전부.
func cmdRetry(args []string) error {
	if len(args) != 1 {
		usage()
	}
	path := "/v1/documents/retry-failed"
	if args[0] != "--all" {
		if _, err := strconv.ParseInt(args[0], 10, 64); err != nil {
			usage()
		}
		path = "/v1/documents/" + args[0] + "/retry"
	}
	var out any
	if err := call(http.MethodPost, path, nil, "", &out); err != nil {
		return err
	}
	printJSON(out)
	return nil
}
