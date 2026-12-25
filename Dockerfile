FROM gcr.io/distroless/static-debian13:nonroot@Name:      gcr.io/distroless/static-debian13:nonroot
MediaType: application/vnd.oci.image.index.v1+json
Digest:    sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
           
Manifests: 
  Name:      gcr.io/distroless/static-debian13:nonroot@sha256:89e00a7e78df216bcbf495e7f43135f03ddbd3e98024a4104731872d6c8cf3c6
  MediaType: application/vnd.oci.image.manifest.v1+json
  Platform:  linux/amd64
             
  Name:      gcr.io/distroless/static-debian13:nonroot@sha256:1bc76f0b74a48a40fc9856f2d412d6dded9c796c5bd36d7a3f4381f24b5f6bd3
  MediaType: application/vnd.oci.image.manifest.v1+json
  Platform:  linux/arm64/v8
             
  Name:      gcr.io/distroless/static-debian13:nonroot@sha256:ac284a84804c7216dde6b1e8d5fb3c293f0c3e4fa6cdeecd5798cbc749b0a8ec
  MediaType: application/vnd.oci.image.manifest.v1+json
  Platform:  linux/arm/v7
             
  Name:      gcr.io/distroless/static-debian13:nonroot@sha256:28b14495190ac1335236405f95367f50488437a8bf9c44b7b2cfb66488b0cea9
  MediaType: application/vnd.oci.image.manifest.v1+json
  Platform:  linux/s390x
             
  Name:      gcr.io/distroless/static-debian13:nonroot@sha256:386bfe2cab84771be3f1cbc110a926a09bb12d9a21c992f5864d30a6c10e6162
  MediaType: application/vnd.oci.image.manifest.v1+json
  Platform:  linux/ppc64le
             
  Name:      gcr.io/distroless/static-debian13:nonroot@sha256:8ee3476ef70702e4a1f5b0b1aadf4be132e031f6954498787a83b98474179747
  MediaType: application/vnd.oci.image.manifest.v1+json
  Platform:  linux/riscv64
ARG TARGETPLATFORM
COPY image/$TARGETPLATFORM/hookhold /usr/local/bin/
COPY image/$TARGETPLATFORM/LICENSE image/$TARGETPLATFORM/NOTICES /licenses/
ENV HOOKHOLD_LISTEN=:8080 HOOKHOLD_DATA=/home/nonroot
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/usr/local/bin/hookhold"]
CMD ["serve"]
