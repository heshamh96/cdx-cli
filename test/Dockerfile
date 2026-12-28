FROM fedora:43
RUN dnf -qy install flatpak flatpak-builder fuse3 dbus-daemon procps-ng diffutils && dnf clean all
RUN flatpak remote-add --if-not-exists flathub https://flathub.org/repo/flathub.flatpakrepo \
 && flatpak install -y --noninteractive flathub org.freedesktop.Platform//25.08 org.freedesktop.Sdk//25.08
