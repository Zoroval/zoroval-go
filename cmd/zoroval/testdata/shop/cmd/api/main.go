package main

import (
	"log"

	"example.com/shop/internal/chat"
	"github.com/gin-gonic/gin"
)

func main() {
	r := gin.Default()
	r.POST("/chat", chat.New().Handle)
	log.Fatal(r.Run(":8080"))
}
