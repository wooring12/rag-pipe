// Package db 는 스키마 변경 파일을 실행 파일 안에 담는다.
package db

import "embed"

//go:embed migrations/*.sql
var Migrations embed.FS
