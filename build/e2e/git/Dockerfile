# A private Git server: one repository, over ssh, for whoever's key is added.
FROM alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc
RUN apk add --no-cache openssh-server git openssl \
	&& ssh-keygen -q -A && adduser -D -s /usr/bin/git-shell git && passwd -u git \
	&& mkdir -p /home/git/.ssh && touch /home/git/.ssh/authorized_keys \
	&& chown -R git /home/git/.ssh && chmod 700 /home/git/.ssh \
	&& git init -q --bare -b main /srv/app.git && chown -R git /srv/app.git \
	&& git config --system safe.directory '*' \
	&& git config --system user.name e2e && git config --system user.email e2e@e2e.test \
	&& git clone -q /srv/app.git /work && git -C /work checkout -q -b main
CMD ["/usr/sbin/sshd", "-D", "-e"]
