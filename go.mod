module jam

go 1.24

require github.com/yuin/goldmark v1.8.8

replace github.com/yuin/goldmark => ./third/goldmark

require github.com/creack/pty v1.1.24

replace github.com/creack/pty => ./third/pty
