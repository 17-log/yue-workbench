package agent

import "golang.org/x/sys/windows"

func enableUTF8Console() {
	_ = windows.SetConsoleOutputCP(65001)
	_ = windows.SetConsoleCP(65001)
}
