package platform

const MissingDockerCLI = "worker 找不到 docker 命令，请安装 Docker CLI 并检查服务的 PATH"

// MissingExecutable keeps the lookup error available to errors.Is/As without
// exposing arguments or the raw lookup failure in API text.
type MissingExecutable struct {
	Hint string
	Err  error
}

func (e *MissingExecutable) Error() string { return e.Hint }
func (e *MissingExecutable) Unwrap() error { return e.Err }
