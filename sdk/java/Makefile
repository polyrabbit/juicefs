GOROOT=$(shell go env GOROOT)
WORKDIR=$(shell pwd)/../..

all: package

ceph: libjfs-ceph
	mvn package -B -Dmaven.test.skip=true

libjfs-ceph: ../../pkg/*/*.go libjfs/*.go
	make -C libjfs ceph

libjfs/libjfs: ../../pkg/*/*.go libjfs/*.go
	make -C libjfs

compile:
	mvn compile -B --quiet
test: libjfs
	mvn test -B --quiet
package: libjfs/libjfs
	mvn package -B -Dmaven.test.skip=true

win: win-package package

win-package: ../../pkg/*/*.go libjfs/*.go
	make -C libjfs win

package-all: libjfs-all
	mvn clean package -B -Dmaven.test.skip=true

deploy-to-maven-repo: libjfs.so
	mvn clean deploy -B -T 8 -Pndp-repo -Dmaven.test.skip=true  -Dmaven.javadoc.skip=true -Dgpg.skip=true -DskipNexusStaging=true

libjfs-all: libjfs.so
	docker run --rm \
		-v ~/go/pkg/mod:/go/pkg/mod \
		-v $(WORKDIR):/go/src/github.com/juicedata/juicefs \
		-v /var/run/docker.sock:/var/run/docker.sock \
		-w /go/src/github.com/juicedata/juicefs/sdk/java/libjfs \
		--entrypoint=/bin/bash \
		juicedata/golang-cross:v1.25.7-0 \
		-c 'make mac win linux-arm64 mac-arm64'

libjfs.so:
	docker run --rm \
		-v ~/go/pkg/mod:/go/pkg/mod \
		-v $(GOROOT):/go \
        -v $(WORKDIR):/go/src/github.com/juicedata/juicefs \
        -v /var/run/docker.sock:/var/run/docker.sock \
        -w /go/src/github.com/juicedata/juicefs/sdk/java/libjfs \
        juicedata/sdk-builder \
        /bin/bash -c 'make'
