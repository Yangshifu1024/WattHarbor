# 定义五个 linux/amd64 生产发布镜像目标。
# 本地全量构建：docker buildx bake -f deploy/docker/docker-bake.hcl --load
variable "IMAGE_PREFIX" {
  default = "wattharbor"
}

variable "IMAGE_TAG" {
  default = "local"
}

variable "IMAGE_REVISION" {
  default = ""
}

group "default" {
  targets = ["central", "gateway", "simulator", "admin-web", "user-h5"]
}

target "publication" {
  context = "."
  dockerfile = "deploy/docker/Dockerfile"
  platforms = ["linux/amd64"]
  labels = {
    "org.opencontainers.image.source" = "https://github.com/Yangshifu1024/WattHarbor"
    "org.opencontainers.image.revision" = IMAGE_REVISION
  }
}

target "central" {
  inherits = ["publication"]
  target = "central"
  tags = ["${IMAGE_PREFIX}-central:${IMAGE_TAG}"]
}

target "gateway" {
  inherits = ["publication"]
  target = "gateway"
  tags = ["${IMAGE_PREFIX}-gateway:${IMAGE_TAG}"]
}

target "simulator" {
  inherits = ["publication"]
  target = "simulator"
  tags = ["${IMAGE_PREFIX}-simulator:${IMAGE_TAG}"]
}

target "admin-web" {
  inherits = ["publication"]
  target = "admin-web"
  tags = ["${IMAGE_PREFIX}-admin-web:${IMAGE_TAG}"]
}

target "user-h5" {
  inherits = ["publication"]
  target = "user-h5"
  tags = ["${IMAGE_PREFIX}-user-h5:${IMAGE_TAG}"]
}
