# Local Uncloud-in-Docker image. Run mise run ucind:image to prepare the build context.
FROM docker:29.4.0-dind AS ucind

RUN addgroup -S uncloud && adduser -SHD -h /nonexistent -G uncloud -g "" uncloud
RUN apk --no-cache add socat wireguard-tools

# The native Linux kit uses glibc, while the Docker image uses musl.
COPY runtime/ /
COPY entrypoint.sh uncloudd post /usr/local/bin/

ENTRYPOINT ["entrypoint.sh"]
CMD ["uncloudd"]
