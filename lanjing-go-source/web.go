package main

import _ "embed"

// indexHTML 从 web/index.html 嵌入，前端代码独立维护，编译时打进二进制
//go:embed web/index.html
var indexHTML string
