// 消费事件、最终结果、取消与关闭。

package chat

type Stream interface {
	Next() bool
	Event() Event
	Result() (Response, error)
	Close() error
}
