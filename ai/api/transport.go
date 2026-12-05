// 可注入的 HTTP 执行契约。

package api

import (
	"net/http"
)

type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}
